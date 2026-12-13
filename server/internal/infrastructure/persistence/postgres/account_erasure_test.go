package postgres

import (
	"context"
	"os"
	"testing"
)

func TestEraseAccountRows(t *testing.T) {
	if os.Getenv("ARRAN_TEST_DATABASE_URL") == "" {
		t.Skip("isolated PostgreSQL required")
	}
	ctx := context.Background()
	r := openReconciliationRepository(t)
	db := r.db.DB
	var owner string
	if err := db.QueryRow("SELECT evidence_owner_id FROM users WHERE id=701").Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
 INSERT INTO auth_sessions SELECT id::text,id,'hash',now()+interval '1 hour' FROM users WHERE id IN (701,702);
 INSERT INTO auth_attempts SELECT encode(sha256(convert_to('user:'||username,'UTF8')),'hex'),1,now() FROM users WHERE id IN (701,702);
 INSERT INTO auth_attempts VALUES ('shared',1,now());
 INSERT INTO ai_user_consents(user_id) VALUES(701),(702);
 INSERT INTO transactions(user_id,transaction_date,description,normalized_merchant,amount,transaction_type,category,source,source_account_name,fingerprint,imported_at,raw_data_json)
 SELECT id,'2026-12-13','sample','sample',100,'expense','test','source','account','same','time','{}' FROM users WHERE id IN (701,702);
 INSERT INTO consultations(id,user_id,created_at,user_message,inferred_category,ai_recommendation,ai_reasoning_summary,current_situation,alternative,final_question,budget_snapshot_json,status,response_source)
 SELECT id,id,'time','message','category','answer','reason','situation','','','{}','done','source' FROM users WHERE id IN (701,702);
 INSERT INTO consultation_messages(consultation_id,user_id,role,content,created_at) VALUES(701,701,'user','message','time'),(702,702,'user','message','time');
 INSERT INTO sync_consultation_reservations(id,user_id,month,consultation_count,consultation_limit,state) VALUES('done',701,'2026-12',1,10,'completed');
 `); err != nil {
		t.Fatal(err)
	}
	const request = "INSERT INTO withdrawal_requests(user_id,deletion_requested) VALUES(701,true);"
	for _, tc := range []struct {
		name, setup string
		replay      bool
	}{
		{"missing request", "", false},
		{"legacy request", "INSERT INTO withdrawal_requests(user_id) VALUES(701)", true},
		{"busy", request + "INSERT INTO ai_consent_inflight(id,user_id,version) VALUES('busy',701,'v1')", false},
		{"immutable namespace", request + "INSERT INTO evidence_operation_namespace(operation_id,owner_user_id,source) VALUES(repeat('1',32),701,'intent')", false},
		{"unowned legacy message", request + "UPDATE consultation_messages SET user_id=NULL WHERE user_id=701", false},
		{"unsafe cascade", request + "CREATE TABLE unrelated(account BIGINT REFERENCES users(id) ON DELETE CASCADE)", false},
		{"hidden rows", request + "ALTER TABLE transactions ENABLE ROW LEVEL SECURITY", false},
		{"unexpected trigger", request + "CREATE FUNCTION omit_delete() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END; $$; CREATE TRIGGER omit_delete BEFORE DELETE ON transactions FOR EACH ROW EXECUTE FUNCTION omit_delete()", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if tc.setup != "" {
				if _, err = tx.Exec(tc.setup); err != nil {
					t.Fatal(err)
				}
			}
			if err = eraseAccountRows(ctx, tx, owner, tc.replay); err == nil {
				t.Fatal("unsafe deletion accepted")
			}
		})
	}
	for _, replay := range []bool{true, false} {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if !replay {
			if _, err = tx.Exec(request); err != nil {
				t.Fatal(err)
			}
		}
		if err = eraseAccountRows(ctx, tx, owner, replay); err != nil {
			t.Fatal(err)
		}
		var ok bool
		if err = tx.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM users WHERE id=701)
 AND NOT EXISTS(SELECT 1 FROM auth_attempts WHERE key=encode(sha256(convert_to('user:fixture701','UTF8')),'hex'))
 AND EXISTS(SELECT 1 FROM auth_attempts WHERE key=encode(sha256(convert_to('user:fixture702','UTF8')),'hex'))
 AND EXISTS(SELECT 1 FROM auth_attempts WHERE key='shared')
 AND EXISTS(SELECT 1 FROM users u JOIN transactions tr ON tr.user_id=u.id JOIN ai_user_consents ai ON ai.user_id=u.id
 JOIN auth_sessions s ON s.user_id=u.id JOIN consultation_messages m ON m.user_id=u.id WHERE u.id=702)`).Scan(&ok); err != nil || !ok {
			t.Fatalf("wrong remaining data: %v", err)
		}
		if replay {
			if err = tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if _, err = tx.Exec("INSERT INTO users(id,username,password_hash) VALUES(701,'fixture701','replacement')"); err != nil {
			t.Fatal(err)
		}
		if err = eraseAccountRows(ctx, tx, owner, true); err != nil {
			t.Fatal(err)
		}
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM users WHERE id=701 AND evidence_owner_id<>$1)", owner).Scan(&ok); err != nil || !ok {
			t.Fatal("replay erased replacement")
		}
		if err = tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}
