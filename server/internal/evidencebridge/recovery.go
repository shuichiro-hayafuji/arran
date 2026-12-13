package evidencebridge

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/shuichirohayafuji/spendable-today/server/internal/evidenceauthority"
	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

// RecoverySource holds one verified table and one non-expiring lease for a
// single offline restore attempt. No automatic unlock on an ambiguous outcome.
type RecoverySource struct {
	manifest restoreevidence.RecoveryManifest
	lease    *evidenceauthority.Lease
}

type RecoveryManifest = restoreevidence.RecoveryManifest

func OpenRecovery(ctx context.Context, raw io.Reader, pin string, credentials io.Reader, distinctFrom string, preflight func(RecoveryManifest) error) (*RecoverySource, error) {
	fail := evidenceauthority.ErrUnconfirmed
	data, err := io.ReadAll(io.LimitReader(raw, restoreevidence.MaxManifestBytes+1))
	if err != nil {
		return nil, fail
	}
	m, err := restoreevidence.ParseRecoveryManifest(data, pin, time.Now())
	if err != nil {
		return nil, fail
	}
	var session struct {
		Version                                    int
		AccessKeyID, SecretAccessKey, SessionToken string
		Expiration                                 time.Time
	}
	b, err := io.ReadAll(io.LimitReader(credentials, 65537))
	defer clear(b)
	if err != nil || len(b) > 65536 || json.Unmarshal(b, &session) != nil || session.Version != 1 || session.AccessKeyID == distinctFrom || preflight == nil || preflight(m) != nil {
		return nil, fail
	}
	provider := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: session.AccessKeyID, SecretAccessKey: session.SecretAccessKey, SessionToken: session.SessionToken, Expires: session.Expiration, CanExpire: true}, nil
	})
	a, err := evidenceauthority.OpenAWS(ctx, evidenceauthority.Config{Region: "ap-northeast-1", Account: m.Account, PrincipalARN: m.PrincipalARN, Table: m.Table, TableID: m.TableID, LedgerID: m.Head.LedgerID}, provider)
	if err != nil {
		return nil, fail
	}
	l, err := a.Acquire(ctx)
	if err != nil {
		return nil, fail
	}
	return &RecoverySource{manifest: m, lease: l}, nil
}

func (s *RecoverySource) Inspect(ctx context.Context) (restoreevidence.RecoveryManifest, error) {
	if s == nil || s.lease == nil {
		return restoreevidence.RecoveryManifest{}, evidenceauthority.ErrUnconfirmed
	}
	m := s.manifest
	m.ConsentOwners = append([]string(nil), m.ConsentOwners...)
	store := restoreevidence.DynamoStore{Table: m.Table, LedgerID: m.Head.LedgerID, Client: s.lease.Client()}
	if _, err := store.InspectConsentEpochV5Restore(ctx, m.Head, m.ConsentOwners); err != nil {
		return restoreevidence.RecoveryManifest{}, evidenceauthority.ErrUnconfirmed
	}
	m.Owners = append([]restoreevidence.RecoveryOwner{}, m.Owners...)
	return m, nil
}

func (s *RecoverySource) Valid(ctx context.Context) error   { return s.lease.Valid(ctx) }
func (s *RecoverySource) Release(ctx context.Context) error { return s.lease.Release(ctx) }
