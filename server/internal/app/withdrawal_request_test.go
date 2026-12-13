package app

import (
	"context"
	"testing"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

type withdrawalStoreFake struct{ ids []int64 }

func (s *withdrawalStoreFake) AccountDeletionReady(context.Context) bool { return true }
func (s *withdrawalStoreFake) WithdrawalStatus(_ context.Context, id int64) (bool, bool, error) {
	s.ids = append(s.ids, id)
	return false, false, nil
}
func (s *withdrawalStoreFake) RequestAccountDeletion(_ context.Context, id int64) error {
	s.ids = append(s.ids, id)
	return nil
}
func TestWithdrawalRequestServiceBindsAuthenticatedOwner(t *testing.T) {
	store := &withdrawalStoreFake{}
	service := withdrawalRequestService{repository: store, enabled: true}
	if err := (withdrawalRequestService{repository: store}).RequestAccountDeletion(identity.WithUser(context.Background(), 1)); err == nil {
		t.Fatal("request accepted when the batch is disabled")
	}
	if err := service.RequestAccountDeletion(context.Background()); err == nil {
		t.Fatal("missing user accepted")
	}
	if _, _, err := service.WithdrawalStatus(context.Background()); err == nil {
		t.Fatal("missing user accepted")
	}
	if len(store.ids) != 0 {
		t.Fatal("missing user reached store")
	}
	if err := service.RequestAccountDeletion(identity.WithUser(context.Background(), 3)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.WithdrawalStatus(identity.WithUser(context.Background(), 8)); err != nil {
		t.Fatal(err)
	}
	if len(store.ids) != 2 || store.ids[0] != 3 || store.ids[1] != 8 {
		t.Fatalf("wrong owners %v", store.ids)
	}
}
