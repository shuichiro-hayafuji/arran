package restoreevidence_test

import (
	"reflect"
	"testing"

	"github.com/shuichirohayafuji/spendable-today/server/internal/restoreevidence"
)

func TestOnlyOwnerFencedWritersAreExported(t *testing.T) {
	typ := reflect.TypeOf(restoreevidence.DynamoStore{})
	for _, name := range []string{"Append", "AppendWithdrawalV2"} {
		if _, ok := typ.MethodByName(name); ok {
			t.Fatalf("raw writer %s is exported", name)
		}
	}
	for _, name := range []string{"AppendOwnerFenced", "AppendWithdrawalV2OwnerFenced"} {
		if _, ok := typ.MethodByName(name); !ok {
			t.Fatalf("missing fenced writer %s", name)
		}
	}
}
