package restoreevidence

import (
	"context"
	"fmt"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// maxMixedReadEvents bounds memory and read cost. A larger history is unknown,
// not a truncated success; future paging must preserve the same guarantees.
const maxMixedReadEvents = 10000

// Retained event strings are bounded separately from the number of records.
// A single DynamoDB item is received before this reader can measure it.
const maxMixedHistoryBytes = 16 << 20

// ReadLease is a caller-supplied observation, not proof of an exclusive writer
// fence. Its identity, lifetime and relation to the DynamoDB client are not
// established by this package.
type ReadLease interface {
	Valid(context.Context) error
}

// UntrustedDynamoInspection contains data read and checked against the same
// observed head twice. It does not authorize replay or publication and does not
// prove a genuine or fresh head, owner identity, or the absence of writers.
type UntrustedDynamoInspection struct {
	Head       Head
	Inspection UntrustedMixedInspection
}

// InspectMixedRead reads each known generation by exact key with strong reads;
// it does not use DynamoDB Query or pagination. maxEvents is mandatory and an
// over-limit, incomplete, inconsistent, unknown or failed read returns no data.
// v1 items use the existing unversioned layout exactly. v2 accepts only the
// proposed explicit format_version=2 layout; no v2 writer is implemented here.
func (s DynamoStore) InspectMixedRead(ctx context.Context, lease ReadLease, maxEvents int, candidateOwners []string) (UntrustedDynamoInspection, error) {
	if !s.valid() || lease == nil || maxEvents <= 0 || maxEvents > maxMixedReadEvents || len(candidateOwners) > maxMixedReadEvents || lease.Valid(ctx) != nil {
		return UntrustedDynamoInspection{}, ErrUnknown
	}
	head, err := s.readMixedHead(ctx)
	if err != nil || head.Generation == 0 || head.Generation > uint64(maxEvents) {
		return UntrustedDynamoInspection{}, ErrUnknown
	}
	records := make([]MixedRecord, 0, int(head.Generation))
	retainedBytes := 0
	for generation := uint64(1); generation <= head.Generation; generation++ {
		if lease.Valid(ctx) != nil {
			return UntrustedDynamoInspection{}, ErrUnknown
		}
		record, err := s.readMixedEvent(ctx, generation)
		if err != nil {
			return UntrustedDynamoInspection{}, ErrUnknown
		}
		retainedBytes, err = countMixedRecordBytes(retainedBytes, record)
		if err != nil {
			return UntrustedDynamoInspection{}, ErrUnknown
		}
		records = append(records, record)
	}
	inspection, err := InspectMixedHistory(head, records, candidateOwners)
	if err != nil {
		return UntrustedDynamoInspection{}, ErrUnknown
	}
	if lease.Valid(ctx) != nil {
		return UntrustedDynamoInspection{}, ErrUnknown
	}
	last, err := s.readMixedHead(ctx)
	if err != nil || last != head || lease.Valid(ctx) != nil {
		return UntrustedDynamoInspection{}, ErrUnknown
	}
	return UntrustedDynamoInspection{Head: head, Inspection: inspection}, nil
}

func countMixedRecordBytes(used int, record MixedRecord) (int, error) {
	var fields []string
	if record.V1 != nil && record.V2 == nil && record.V3 == nil && record.V4 == nil {
		e := record.V1
		fields = []string{e.LedgerID, e.OwnerID, e.OperationID, e.RelatedOperationID, e.PolicyVersion, e.Kind, e.Previous, e.Digest}
	} else if record.V1 == nil && record.V2 != nil && record.V3 == nil && record.V4 == nil {
		e := record.V2
		fields = []string{e.LedgerID, e.OwnerID, e.OperationID, e.RequestOperationID, e.Kind, e.RequestedAt, e.Previous, e.Digest}
	} else if record.V1 == nil && record.V2 == nil && record.V3 != nil && record.V4 == nil {
		e := record.V3
		fields = []string{e.LedgerID, e.OwnerID, e.OperationID, e.PreparationOperationID, e.PreparationDigest, e.LogicalAt, e.Previous, e.Digest}
	} else if record.V1 == nil && record.V2 == nil && record.V3 == nil && record.V4 != nil {
		e := record.V4
		fields = []string{e.LedgerID, e.OwnerID, e.OperationID, e.RequestOperationID, e.AdmissionOperationID, e.AdmissionDigest, e.EligibleAt, e.ProcessedAt, e.Previous, e.Digest}
	} else {
		return 0, ErrUnknown
	}
	if used < 0 || used > maxMixedHistoryBytes {
		return 0, ErrUnknown
	}
	for _, field := range fields {
		if len(field) > maxMixedHistoryBytes-used {
			return 0, ErrUnknown
		}
		used += len(field)
	}
	return used, nil
}

// readMixedHead is deliberately stricter than the existing ReadHead so that
// unknown attributes cannot be silently discarded between the two reads.
func (s DynamoStore) readMixedHead(ctx context.Context) (Head, error) {
	out, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(s.headKey()), ConsistentRead: boolptr(true)})
	if err != nil || out == nil || len(out.Item) != 3 {
		return Head{}, ErrUnknown
	}
	key, keyOK := out.Item["pk"].(*types.AttributeValueMemberS)
	num, numOK := out.Item["generation"].(*types.AttributeValueMemberN)
	digest, digestOK := out.Item["digest"].(*types.AttributeValueMemberS)
	if !keyOK || !numOK || !digestOK || key == nil || num == nil || digest == nil || key.Value != s.headKey() {
		return Head{}, ErrUnknown
	}
	generation, err := strconv.ParseUint(num.Value, 10, 64)
	if err != nil || strconv.FormatUint(generation, 10) != num.Value || (generation == 0 && digest.Value != "") || (generation > 0 && !validDigest(digest.Value)) {
		return Head{}, ErrUnknown
	}
	return Head{LedgerID: s.LedgerID, Generation: generation, Digest: digest.Value}, nil
}

// ReadWithdrawalHead requires the complete known head format. It does not
// establish the head's authority or freshness.
func (s DynamoStore) ReadWithdrawalHead(ctx context.Context) (Head, error) {
	if !s.valid() {
		return Head{}, ErrUnknown
	}
	return s.readMixedHead(ctx)
}

func (s DynamoStore) readMixedEvent(ctx context.Context, generation uint64) (MixedRecord, error) {
	key := fmt.Sprintf("EVENT#%s#%020d", s.LedgerID, generation)
	out, err := s.Client.GetItem(ctx, &dynamodb.GetItemInput{TableName: &s.Table, Key: pk(key), ConsistentRead: boolptr(true)})
	if err != nil || out == nil || out.Item == nil {
		return MixedRecord{}, ErrUnknown
	}
	str := func(name string) (string, bool) {
		v, ok := out.Item[name].(*types.AttributeValueMemberS)
		if !ok || v == nil {
			return "", false
		}
		return v.Value, true
	}
	pkValue, pkOK := str("pk")
	ledger, ledgerOK := str("ledger_id")
	owner, ownerOK := str("owner_id")
	operation, operationOK := str("operation_id")
	kind, kindOK := str("kind")
	previous, previousOK := str("previous")
	digest, digestOK := str("digest")
	num, numberOK := out.Item["generation"].(*types.AttributeValueMemberN)
	if !pkOK || !ledgerOK || !ownerOK || !operationOK || !kindOK || !previousOK || !digestOK || !numberOK || num == nil || pkValue != key || ledger != s.LedgerID {
		return MixedRecord{}, ErrUnknown
	}
	n, err := strconv.ParseUint(num.Value, 10, 64)
	if err != nil || n != generation || strconv.FormatUint(n, 10) != num.Value {
		return MixedRecord{}, ErrUnknown
	}
	version, hasVersion := out.Item["format_version"]
	if !hasVersion {
		if len(out.Item) != 10 {
			return MixedRecord{}, ErrUnknown
		}
		related, relatedOK := str("related_operation_id")
		policy, policyOK := str("policy_version")
		if !relatedOK || !policyOK {
			return MixedRecord{}, ErrUnknown
		}
		e := Entry{LedgerID: ledger, Generation: n, OwnerID: owner, OperationID: operation, RelatedOperationID: related, PolicyVersion: policy, Kind: kind, Previous: previous, Digest: digest}
		return MixedRecord{Version: 1, V1: &e}, nil
	}
	v, ok := version.(*types.AttributeValueMemberN)
	if ok && v != nil && v.Value == "3" {
		if len(out.Item) != 13 || kind != "admission_confirmed" {
			return MixedRecord{}, ErrUnknown
		}
		parentID, ok1 := str("preparation_operation_id")
		parentDigest, ok2 := str("preparation_digest")
		logicalAt, ok3 := str("logical_at")
		parentGen, ok4 := out.Item["preparation_generation"].(*types.AttributeValueMemberN)
		if !ok1 || !ok2 || !ok3 || !ok4 || parentGen == nil {
			return MixedRecord{}, ErrUnknown
		}
		pg, err := strconv.ParseUint(parentGen.Value, 10, 64)
		if err != nil || strconv.FormatUint(pg, 10) != parentGen.Value {
			return MixedRecord{}, ErrUnknown
		}
		e := AdmissionV3{Version: 3, LedgerID: ledger, Generation: n, OwnerID: owner, OperationID: operation, PreparationOperationID: parentID, PreparationGeneration: pg, PreparationDigest: parentDigest, LogicalAt: logicalAt, Previous: previous, Digest: digest}
		if !validAdmissionV3(e) {
			return MixedRecord{}, ErrUnknown
		}
		return MixedRecord{Version: 3, V3: &e}, nil
	}
	if ok && v != nil && v.Value == "4" {
		if len(out.Item) != 15 || kind != "withdrawal_completed_v4" {
			return MixedRecord{}, ErrUnknown
		}
		request, ok1 := str("request_operation_id")
		admission, ok2 := str("admission_operation_id")
		admissionDigest, ok3 := str("admission_digest")
		eligible, ok4 := str("eligible_at")
		processed, ok5 := str("processed_at")
		admissionGen, ok6 := out.Item["admission_generation"].(*types.AttributeValueMemberN)
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || admissionGen == nil {
			return MixedRecord{}, ErrUnknown
		}
		ag, e := strconv.ParseUint(admissionGen.Value, 10, 64)
		if e != nil || strconv.FormatUint(ag, 10) != admissionGen.Value {
			return MixedRecord{}, ErrUnknown
		}
		event := CompletionV4{Version: 4, LedgerID: ledger, OwnerID: owner, OperationID: operation, RequestOperationID: request, AdmissionOperationID: admission, Generation: n, AdmissionGeneration: ag, AdmissionDigest: admissionDigest, EligibleAt: eligible, ProcessedAt: processed, Previous: previous, Digest: digest}
		if !validCompletionV4(event) {
			return MixedRecord{}, ErrUnknown
		}
		return MixedRecord{Version: 4, V4: &event}, nil
	}
	if !ok || v == nil || v.Value != "2" || len(out.Item) != 11 {
		return MixedRecord{}, ErrUnknown
	}
	requestedAt, timeOK := str("requested_at")
	requestID, requestOK := str("request_operation_id")
	if !timeOK || !requestOK {
		return MixedRecord{}, ErrUnknown
	}
	e := WithdrawalV2{Version: 2, LedgerID: ledger, Generation: n, OwnerID: owner, OperationID: operation, RequestOperationID: requestID, Kind: kind, RequestedAt: requestedAt, Previous: previous, Digest: digest}
	return MixedRecord{Version: 2, V2: &e}, nil
}

// ValidateMixedBudget bounds untrusted mixed input before opening a DB transaction.
func ValidateMixedBudget(records []MixedRecord) error {
	if len(records) == 0 || len(records) > maxMixedReadEvents {
		return ErrUnknown
	}
	used := 0
	for _, record := range records {
		var err error
		used, err = countMixedRecordBytes(used, record)
		if err != nil {
			return ErrUnknown
		}
	}
	return nil
}
