package app

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shuichirohayafuji/spendable-today/server/internal/identity"
)

type withdrawalStoreFake struct {
	ids         []int64
	unavailable bool
}

func (s *withdrawalStoreFake) AccountDeletionReceipt(_ context.Context, id int64) (string, string, error) {
	return "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "2026-12-13T00:00:00.000000Z", nil
}

func fixtureAdmission(t *testing.T, deny, deniedWrite *atomic.Bool) admissionSocket {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "arran-admit-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	addr := filepath.Join(dir, "test.sock")
	listener, err := net.Listen("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			request, _ := io.ReadAll(c)
			msg := string(request)
			if msg == "READY\n" || (msg == "PREPARE\n" && !deniedWrite.Load()) || (!deny.Load() && strings.HasPrefix(msg, "SEAL ")) {
				io.WriteString(c, "OK\n")
			}
			c.Close()
		}
	}()
	return admissionSocket(addr)
}

func (s *withdrawalStoreFake) AccountDeletionReady(context.Context) bool { return !s.unavailable }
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
	var deny atomic.Bool
	service := withdrawalRequestService{repository: store, enabled: true, preservation: fixtureAdmission(t, &deny, &deny)}
	if _, err := (withdrawalRequestService{repository: store}).RequestAccountDeletion(identity.WithUser(context.Background(), 1)); err == nil {
		t.Fatal("request accepted when the batch is disabled")
	}
	if _, err := service.RequestAccountDeletion(context.Background()); err == nil {
		t.Fatal("missing user accepted")
	}
	if _, _, err := service.WithdrawalStatus(context.Background()); err == nil {
		t.Fatal("missing user accepted")
	}
	if len(store.ids) != 0 {
		t.Fatal("missing user reached store")
	}
	if _, err := service.RequestAccountDeletion(identity.WithUser(context.Background(), 3)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.WithdrawalStatus(identity.WithUser(context.Background(), 8)); err != nil {
		t.Fatal(err)
	}
	if len(store.ids) != 3 || store.ids[0] != 3 || store.ids[1] != 3 || store.ids[2] != 8 {
		t.Fatalf("wrong owners %v", store.ids)
	}
}

func TestStaleDeletionHealthSkipsWriteProbe(t *testing.T) {
	store := &withdrawalStoreFake{unavailable: true}
	socket := fixtureAdmission(t, &atomic.Bool{}, &atomic.Bool{})
	service := withdrawalRequestService{repository: store, enabled: true, preservation: socket}
	if _, err := service.RequestAccountDeletion(identity.WithUser(context.Background(), 3)); err == nil || len(store.ids) != 1 {
		t.Fatal("unready database reached admission")
	}
}

func (s *withdrawalStoreFake) DeletionCompleted(context.Context, string) (bool, error) {
	return false, nil
}
