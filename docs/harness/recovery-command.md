# 削除を再適用した候補 DB の照合

[削除台帳の復元](../../infra/operations/account-deletion.md)を終えた、移行040まで適用した新規 `arran_restore_*` DB が対象。API、ジョブ、旧版、外部台帳を直接書き換えられる処理をすべて停止し、処理中の通信が解消したことを確認してから、管理用ホストで実行する。手順の途中でも終了後でも、公開先の変更やアプリからの接続許可は行わない。

## 準備

1. バックアップから独立した保管先で、書き込み停止時点の削除台帳と同意台帳の最新記録、全申込を含む本人一覧を確認する。削除台帳には完了前の申込がないため、バックアップの会員状態だけから一覧を作れない。照合値がない場合や旧版の書き込みを排除できない場合は中止する。
2. `restore.sh` が新規 DB への復元と削除台帳の再適用（`account-deletion replay`）に成功したことを確認する。移行039のダンプでは、**再適用の成功後に限り**、候補 DB だけを指す `arran_migrator` の `DATABASE_URL` でこの版の `spendable-today migrate` を実行し、移行040を適用する。移行039より前のダンプは対象外。移行によって削除台帳の元の識別子を作り直してはいけない。
3. 候補 DB の名前と OID、移行者の接続先、対象クラスタの同一性を確認する。DB の所有者は postgres で、移行者は arran_migrator のみとし、arran_runtime の CONNECT と他の接続を停止する。DB 名や OID だけで別クラスタを区別できないため、接続先と認証も独立に確認する。
4. 接続設定を上書きしていない新しい移行者セッションで、次の SQL を実行する。履歴が001〜040まで揃い、候補 ID が32桁の小文字16進数であることを確認する。ID は削除再適用の成功後に `restore.sh` が DB 単位で設定する。空欄や不一致なら中断し、手作業で ID を発行・変更しない。照合後はセッションを閉じる。

   ```sql
   SELECT current_database(), oid, current_setting('arran.recovery_candidate_id', true)
     FROM pg_database WHERE datname = current_database();
   SELECT version FROM public.schema_migrations ORDER BY version;
   ```

5. 次の順で JSON を作り、確認したファイル全体の SHA-256 を別の認証済み経路で実行者に渡す。ファイルと同じ経路でハッシュを渡すだけでは改変や古い一覧を判別できない。ファイルは4 MiB以下。項目の省略、重複、余分な項目は拒否する。日時は UTC の RFC 3339 形式で、不要な末尾のゼロを省き、小数点以下は最大6桁とする。

| 項目（順序どおり） | 内容 |
| --- | --- |
| RunID, CandidateID | RunID は今回発行する32桁の小文字16進数。CandidateID は手順4で取得した値に限定する |
| Database, DatabaseOID | 候補 DB 名と OID（数値） |
| Account, PrincipalARN, Table, TableID | 東京の同意台帳の AWS アカウント、照合用の一時セッションの本人 ARN、テーブル名、固定テーブル ID |
| DeletionLedgerID, DeletionHead | 独立した削除台帳の識別子と最新ダイジェスト |
| Head | LedgerID, Generation（数値）, Digest の順に記載する同意台帳 v5 の最新記録 |
| ConsentOwners | 同意台帳の全本人 ID の配列。削除済みでも履歴が残る本人を含める。空の台帳やイベントのない初期行は扱えない |
| Owners | 削除再適用後の全会員の配列。1万件まで。各要素は OwnerID, UserID（数値）, Status, RequestedAt, CompletedAt の順。未設定の日時も空文字列で指定する |

`active` は申込なし、`legacy_pending` は旧申込の受付済み、`legacy_completed` は旧申込の論理退会済みを表す。旧申込には受付時刻、完了済みなら翌日以降の日本時間0時を迎えた後の完了時刻も必要。旧申込は履歴や取引を削除しない。`deletion_pending` は新規削除申込の受付済みで、候補 DB にも同じ本人・受付時刻・削除意思が残っている場合のみ照合できる。申込が欠落していたら復元を止める。削除済みの本人は Owners に含めない。同意履歴のない会員がいてもよい。同意台帳にだけ現れ、削除済みとも確認できない本人は拒否する。

## 実行と確認

`server/` で `go build -o /tmp/restore-withdrawal ./cmd/restore-withdrawal` を実行し、検証した成果物を管理用ホストに配置する。候補 DB の `ARRAN_RESTORE_DATABASE_URL`、独立台帳の `ARRAN_DELETION_JOURNAL_URL`、独立確認した `ARRAN_RESTORE_MANIFEST_SHA256` を当該プロセスにだけ渡す。同意台帳の照合とリースの取得・解除には専用の短期セッションを標準入力から渡す。秘密情報をファイル、引数、ログに残さない。

削除台帳を DynamoDB にした場合は、[削除台帳の設定](../../infra/operations/deletion-dynamo.md)に従い、同意台帳と別のテーブル、別のロールの短期セッションを用意する。次の環境変数を `restore-withdrawal` に渡す。

- `ARRAN_DELETION_JOURNAL_URL=dynamodb`、`ARRAN_DELETION_AWS_ACCOUNT`、`ARRAN_DELETION_TABLE_ID`、`ARRAN_DELETION_LEDGER_ID`。最後の値は名簿の DeletionLedgerID と一致させる。
- 削除台帳用の `AWS_ACCESS_KEY_ID`、`AWS_SECRET_ACCESS_KEY`、`AWS_SESSION_TOKEN`、`AWS_CREDENTIAL_EXPIRATION`（RFC 3339）。両セッションとも処理の上限30分を超える有効期間を確保する。同意台帳用のプロファイルから得た認証情報をこれらの変数に流用しない。

独立した PostgreSQL 台帳を使う場合は `ARRAN_DELETION_JOURNAL_URL` にその接続 URL を指定する。接続に失敗しても台帳の種類は切り替えない。以下の `RECOVERY_PROFILE` は同意台帳専用。名簿の PrincipalARN と同じセッションであることを確認する。

```sh
aws configure export-credentials --profile "$RECOVERY_PROFILE" --format process | ./restore-withdrawal "$MANIFEST"
```

リース取得前に移行状態、候補の ID・名前・OID、他の接続と権限を検査する。別ロールの接続は種類が見えない場合も拒否する。削除台帳が DynamoDB の場合は、短期認証情報と対象テーブルの設定も確認する。事前検査だけで台帳の全履歴や権限の完全性は証明できない。

同意台帳のリースを取得し、削除台帳のロックと候補 DB のテーブルロックを保持する。更新前後で最新記録、本人、申込、権限、接続状態を照合する。全セッションと全員の過去の同意、旧バッチの健康情報を失効させる。外部 AI 送信には、再ログイン後に本人の再同意が必要。移行040以降は、DB 固有の候補 ID ごとに照合記録を追記する。同じ候補では同一計画の再照合に限る。再ダンプを別の候補に復元した場合も過去の行は削除・変更しない。

エラー、応答不明、期限超過時は候補を非公開に保つ。結果不明のまま DynamoDB のリースを自動解除しない。独立台帳、処理記録、旧処理の停止状況を管理者が照合するまで、リースを手動で消したり受付を再開したりしない。成功後も別の書き込みがあれば、先の結果で公開可否を判断できない。通常の受付経路での独立記録と公開切替はこのコマンドの対象外。
