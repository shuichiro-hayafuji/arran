# 本番用の削除台帳

東京リージョンのDynamoDB Standardをオンデマンドで使う。アプリDBの復元とは切り離し、削除台帳専用のテーブルを1つ用意する。同意履歴用・検証用のテーブルは流用しない。常時稼働する台帳用DBインスタンスは追加しない。専用テーブルに保存するのはランダムな本人識別子、連番、検証用ハッシュと処理中のロック情報。氏名・相談本文・取引明細は記録しない。

## 費用の目安

[AWSの東京リージョン料金表](https://pricing.us-east-1.amazonaws.com/offers/v1.0/aws/AmazonDynamoDB/current/ap-northeast-1/index.json)の2026-12-10公開分。読み取り100万単位あたり0.1425米ドル、書き込み100万単位あたり0.715米ドル。月間のデータ保存は1GBあたり0.285米ドル、ポイントインタイムリカバリ（PITR）は同0.228米ドルとして試算した。

| 月間の読み取り単位 | 月間の書き込み単位 | 表・PITRそれぞれの想定容量 | 月額の目安 |
| ---: | ---: | ---: | ---: |
| 100,000 | 10,000 | 0.01 GB | 0.02653米ドル |
| 1,000,000 | 100,000 | 0.1 GB | 0.26530米ドル |

実測値や料金上限ではない。無料枠は引かず、税・通信・復旧時のリストア・監視等を含めていない。トランザクションや強整合読み取りを含む課金単位で、削除者数やAPIコール回数とは異なる。履歴を毎回全件読み直すため、件数と検証回数が増えると読み取り量と処理時間が増える。本番導入時に消費量と所要時間を測る。

## 初回の準備

1. [削除と復元の手順](account-deletion.md)で移行041までの全移行と保守バイナリを用意し、元のDBから台帳IDを固定する。この新規作成手順はまだ削除記録がない環境だけで使う。既に別の台帳で運用中なら空のテーブルへ切り替えず、全履歴の移行と一致確認まで保留する。
2. `infra/` で `CDK_DEFAULT_ACCOUNT` を対象アカウントに設定し、次のコマンドで専用テンプレートを確認する。既存の本番スタックとは別の入口を使う。

   ```sh
   npx cdk synth --app 'npx ts-node --prefer-ts-exts bin/deletion-journal.ts' --no-lookups -c deletionLedgerId="$ARRAN_DELETION_LEDGER_ID"
   ```

3. 配備対象は `ArranProductionDeletionJournal`。削除保護、PITR、スタック削除・置換時の保持を確認する。暗号化にはAWS所有鍵を使う。自動期限切れは設定しない。管理ポリシーは自動で付与されない。保守ジョブ専用の短期ロールだけに紐付け、API・バックアップ担当や同意台帳のロールには付与しない。ロールに別の広い権限がないことも確認する。
4. `DescribeTable` でテーブルのARNとTableIdを確認し、アプリDBとは独立した設定に保存する。同名のテーブルを再作成した場合も自動では受け入れない。
5. 保守プロセスに次の値を渡す。短期認証情報はログ、Git、コマンド引数、deploy.envに残さない。

| 変数 | 設定 |
| --- | --- |
| `ARRAN_DELETION_JOURNAL_URL` | 固定値 `dynamodb`。接続失敗時に別の台帳へ切り替えない |
| `ARRAN_DELETION_AWS_ACCOUNT` | 東京の専用テーブルを所有する12桁のアカウントID |
| `ARRAN_DELETION_TABLE_ID` | 確認済みのTableId。テーブル名は `arran-production-deletion-journal` に固定 |
| `ARRAN_DELETION_LEDGER_ID` | 移行039で発行し、CDKの設定にも使った識別子 |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `AWS_CREDENTIAL_EXPIRATION` | 同じ一時セッションの情報。期限はRFC 3339で、実行開始時点の残り時間は11分超 |

6. 新規作成時だけ `./account-deletion init-dynamodb` を実行する。通常バッチと復元は初期化しない。応答が不明な場合は重ねて実行せず、head・履歴・ロックの状態を確認する。専用テーブルで初回作成・再初期化拒否・接続先不一致・権限拒否を確認するまでは本番受付を開かない。

## 運用と障害対応

[共通手順](account-deletion.md)のオフライン処理を使う。台帳のキーは `records#台帳ID` と `lock#台帳ID`。履歴は1回98件までに分け、ロックと直前のheadを確認して追記する。履歴の書き込みはトランザクションに限り、削除権限はロックだけに付与する。既存行の上書き防止はプログラムの条件式にも依存する。ジョブの資格情報を持つ相手による改変をIAMだけで完全には防げない。

台帳確定後のDB障害では独立台帳の記録を消さず、隔離したまま再実行する。一部だけ確定した履歴も再適用の対象になる。ロックは時間で解除しない。処理の中断時には全実行元の停止、旧セッションの失効、台帳とDBの整合性を確認し、承認された管理者が残ったロックだけを所有トークンの一致条件付きで解除する。不明な状態では停止を維持する。

処理後に `records#台帳ID` の `head` を強整合で読み、position・digestと台帳IDを独立した変更履歴に保管する。復元時にはこの最新記録と照合したdigestを `ARRAN_DELETION_EXPECTED_HEAD` に指定する。台帳全体を巻き戻した場合、台帳だけからは最新性を確認できない。古い台帳の値をそのまま採用しない。

## 検証

`python3 tools/harness.py check deletion-dynamo` は使い捨てのDynamoDB LocalとPostgreSQL 16で分割追記、競合、台帳破損、DB確定失敗、申込前のダンプからの再削除を検証する。本番の認証・IAM・PITRや実際の料金は検証しない。

## 日次処理と準備確認

単一の Lightsail ホストで、API コンテナ内に全 worker があり、DBに別の書き込み元がない構成に限る。通常API、旧タイマー、バックアップ用IAMには台帳への権限を与えない。

1. `/opt/arran` に同じリリースの `account-deletion`、`deletion-maintenance.sh`、`deletion_job.py`、`deletion_admission.py`、Compose定義と各運用スクリプトを配置する。DBに移行と `grant-runtime.sql` を適用する。保守CLIと下記プロバイダは root 所有の0700、`secrets/` と `state/` も root 所有の0700にする。AWS CLI v2 の `s3api put-object --if-none-match`、東京のバージョニング有効なバックアップバケット、短期ジョブ専用ロールの `deletion-head/<LedgerId>/*` に限った `s3:PutObject` を確認する。
2. `secrets/deletion-binding.json` に `JournalTableArn`、`TableId`、`LedgerId` を設定する。独立保管した検証済みの最新記録を `state/deletion-head.json` に配置する。記録は `VerifiedUTC`、`TableId`、DynamoDB属性形式の `Head`（pk、sk、position、digest）を持つ。両ファイルは root 所有の0600。スナップショット復旧時はホストとDBの保存値を信用せず、別に保持した最新記録と照合する。
3. `secrets/deletion-credentials` は引数なしで実行し、AWS credential_process 形式のJSON（Version=1、AccessKeyId、SecretAccessKey、SessionToken、RFC3339のExpiration）を標準出力だけに返す。残存時間は12分超、最大15分。権限は前述の台帳操作とhead・申込記録の追記だけに絞る。セッションの自動取得ができない場合は受付停止を維持する。APIやDBコンテナ、deploy.envには渡さない。
4. ソケット用に `secrets/admission-credentials` を別に配置する。root所有の0700で、引数なし、JSON形式と有効期限は上記と同じ。STSの固定インラインセッションポリシーで `arn:aws:s3:::<バックアップバケット>/deletion-head/<LedgerId>/requests/*` への `s3:PutObject` のみ許可する。バケットと台帳IDは配備時に固定する。DynamoDB操作、headの書込、読取、削除、一覧取得を許可しない。ソケットサービスからは通常の `deletion-credentials` を隠す。専用の認証に失敗した場合は代替の権限を使わず、受付を閉じる。毎分の再保全と日次ジョブには従来のジョブ用認証を使う。配備時に認証先のロールとセッションポリシーを独立に確認し、専用権限で申込確認用の書込だけが成功し、台帳やheadへのアクセスは許可されないことを検証する。
5. 旧タイマーを無効化し、保守時間を確保する。監視と障害連絡先を整えた上で root で次を実行する。Persistentにより導入直後にも日次処理が走る可能性がある。初回は未処理の実申込がないことを確認する。

```bash
cd /opt/arran
install -d -o root -g root -m 0755 run run/deletion
install -m 0644 arran-admission.socket arran-admission@.service /etc/systemd/system/
install -m 0644 arran-deletion{,-health}.{timer,service} /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now arran-admission.socket
systemctl enable --now arran-deletion.timer arran-deletion-health.timer
systemctl start arran-deletion.service
systemctl start arran-deletion-health.service
systemctl list-timers arran-deletion.timer arran-deletion-health.timer
```

日次処理は配備・バックアップ・本番台帳を使う復元と排他になる。事前検査に失敗したら受付を閉じ、削除を開始しない。事前検査後、APIとCaddyはコンテナの再起動設定を `no` にして `state/deletion-blocked` を置き、Caddy、API、workerの停止を確認して runtime のDB接続権限を取り消す。DB接続と未確定の外部送信を検査し、保守CLIがロック下で独立headを照合する。前日までの削除処理が確定したら、強整合で照合したheadを `deletion-head/<LedgerId>/<20桁のposition>-<ランダム32桁hex>.json` にAES256と新規作成条件で保存する。S3のバージョンIDを確認してローカル記録を置き換える。照合がすべて成功した場合だけDB接続を戻し、API、Caddyを順に起動してHTTPSを確認する。停止記録を解除してから再起動設定を `unless-stopped` に戻す。DBのヘルスチェックは保守用の postgres DB を使う。既存のDBコンテナが再作成される初回更新では、事前にバックアップとAPI、Caddyの停止を済ませてから配備する。

停止後の失敗は自動再試行しない。公開停止とDB隔離を確認し、`journalctl -u arran-deletion.service` を調べる。台帳だけが先に進んだ場合は全書込元の停止・旧認証失効を確認し、独立保管したheadまでの履歴、その後の追記、対象申込、DB適用位置、ロックを照合する。差異が説明できない状態でheadや停止記録を上書きしない。管理者が差分の真正性を確認して最新headを独立保管し、隔離した同じDBに対して再適用する。DBと台帳の一致を確認するまで停止記録を解除しない。

準備確認は毎分、タイマー、当日のリリース別成功記録、短期認証、削除保護、PITR、ロック、台帳の位置、期限超過の未処理申込を検査する。失敗時はDBのヘルス情報を無効にする。検査プロセスが停止しても100秒で失効する。確認後の障害や翌日の成功は保証しない。受付は別設定の `ACCOUNT_DELETION_ENABLED` で制御し、旧設定やヘルス情報だけでは開けない。処理前の申込の独立保全を本番で確認し、[公開前の条件](../../docs/product/account-deletion.md)を満たすまで無効のままにする。

### 不確定な送信があるとき

全会員の通知の送信中・結果不明、AIの送信中、利用量の記録未確定が一つでも残る間、APIは新しい削除申込を受け付けない。運用側でも同じ条件を毎分の検査と停止直前に確認する。停止前に不確定な記録を検出した場合、APIの稼働を続けて保守を延期する。処理終了を確認したら `systemctl start arran-deletion.service` を再実行する。停止直後に初めて検出した場合は隔離を維持する。

毎分の検査と日次バックアップが重なると、バックアップは配備ロックを最長120秒待つ。待機後も取得できない場合や停止記録がある場合は失敗を報告する。最終成功時刻を確認し、取得できなかったバックアップを手動で再実行する。

### 台帳への追記後に元のDBへの反映が止まったとき

この手順は元のDBとコンテナが残っている場合だけに使う。別DBへのバックアップ復元には `restore.sh` を使う。停止記録を削除したり、DynamoDBで見つけた値をそのまま正としたりしない。

1. `state/deletion-blocked` を維持する。API・Caddyの停止、再起動設定 `no`、runtimeとPUBLICの接続拒否、他の書込元の停止、処理中だった短期認証の失効を確認する。台帳のロックが残る場合は上記の障害対応に従う。DBと台帳を手動で変更しない。
2. 管理者が、別保管したS3のバージョン別記録と直前の `state/deletion-head.json`、今回の追記に対応する明示申込・所有者・処理対象日、DBの適用位置、独立した処理記録を照合する。直前の位置から各連番・本人識別子を順に検査して最新digestを再計算する。計算は `sha256(前のdigest + ":" + 10進連番 + ":" + 本人識別子)` の小文字16進表記。重複、欠損、根拠不明、旧申込、異なる台帳の記録がある場合は承認しない。
3. 管理者が照合した結果を `state/deletion-recovery.json` に root 所有の0600で用意する。JSONのキーは `Incident`（停止記録の先頭行）、`TableId`、`PriorHead`（既存の独立記録）、`Head`（検証済みの最新記録）、`StoppedAPI`、`ExternalWork` の6つだけ。両headは上記のDynamoDB属性形式。`StoppedAPI` は停止記録にあるAPIコンテナに対し `docker inspect --format '{{.State.Status}} {{.State.Running}} {{.State.Pid}} {{.State.ExitCode}} {{.State.OOMKilled}} {{.State.FinishedAt}}' "$api_id"` で確認した文字列を使う。終了コード137やOOMのときも、終了状態が `exited false 0` で始まり、停止原因、送信先での処理結果とDBの未完了処理を独立に照合し、未確定分がないと判断できた場合だけ、その終了コード・OOMの有無・終了時刻と `ExternalWork` の値 `independently-reconciled` を明示する。終了状態を消すための再起動、未確定分の削除、承認の自動生成は禁止する。既存ファイルや過去の承認記録も上書きしない。
4. タイマーが有効で旧処理が無効なことを確認し、rootで `cd /opt/arran` 後に `./deletion-maintenance.sh recover` を一度だけ実行する。停止記録のクラスタ識別子、DBのOID、台帳ID、各コンテナ、リリースと照合する。承認は使用時に別名で保存する。元DBで未適用の台帳記録には本人の明示申込を要求し、既に確定した履歴だけを再適用する。新たな対象を台帳に追記しない。中断時は停止と隔離を確認し、使用済みの承認を流用せず照合からやり直す。
5. DB確定後、最新headの一致、新しいS3バージョンとローカル記録の保存、runtimeのCONNECTの復帰、API、Caddy、HTTPSの正常応答、停止記録の解除、両コンテナの再起動設定 `unless-stopped` を確認する。再起動設定だけ戻らなかった場合は、検証済みの同じコンテナへの設定を復旧し、再度確認する。通常の日次処理の成功記録は引き継がない。未処理分を点検し、通常の日次処理と準備検査が改めて成功するまで受付を開かない。

## 受付から深夜の処理までの保全

APIだけに `run/deletion` を読み取り専用でマウントする。既存コンテナを更新し、`/run/arran-admission/admission.sock` に UID 10001 から接続できること、ほかのサービスにはマウントされないことを確認する。ホストでは root 所有のディレクトリを用意する。systemd はソケットを root 所有、0600 で作成し、起動直後に `/usr/bin/chown 10001 /opt/arran/run/deletion/admission.sock` で所有者を変更する。ホストに同じUIDの利用者を登録する必要はない。ホストから見たAPIプロセスのUIDが10001で、このUIDを別の利用者が使っていない構成に限る。更新時は受付を閉じたまま `systemctl daemon-reload` と `systemctl restart arran-admission.socket` を実行する。`systemctl is-active arran-admission.socket` が `active`、`stat -c "%u %a" /opt/arran/run/deletion/admission.sock` が `10001 600` であることを確認する。失敗時は権限を広げず、受付を停止したまま原因を調べる。接続ごとに起動するサービスは相手のUIDと入力形式を検査する。APIにはAWS認証情報を渡さない。ソケットでは削除、DBの更新、任意のファイル操作はできない。

- 受付状況の確認時は `READY` で短期認証を確認する。新規のPUTでは、DBの受付条件を再確認してから登録前に `PREPARE` で `deletion-head/<LedgerId>/requests/probes/<乱数32桁>.json` へ空のJSONオブジェクトを書き込み、S3の暗号化、チェックサム、バージョンIDを確認する。拒否・応答不明時は新規に登録しない。書き込み確認にはPUT料金と保存料がかかる。
- 既存の明示申込の再送時は新しい確認用オブジェクトを作らず、保全結果だけを再確認する。再送時、DB確定直後、受付済みの照会時に `SEAL` を呼ぶ。ホストが本番DBの台帳ID、会員ID、ランダムな本人識別子、申込時刻、利用中で未処理の明示的な削除申込であることを読み取り専用で検査する。旧申込は対象外。保存する本文は空白・改行なしの `{"OwnerId":"<小文字16進32桁>","RequestedAt":"YYYY-MM-DDTHH:MM:SS.ffffffZ"}` だけ。会員ID、相談、取引の情報を含めない。
- 保存先はバージョニング有効な同じバケットの `deletion-head/<LedgerId>/requests/<本文のSHA256小文字16進>-<乱数32桁>.json`。確認用の書き込みも申込記録も `AES256`、SHA256、`If-None-Match: *` を指定する。応答を検証した後、ホストの `state/deletion-receipts/` にバケット、キー、バージョンID、チェックサムを0600で保存する。既存の受領記録は同じ申込にだけ再利用する。
- DB確定後の保全失敗・応答不明時は503を返す。受付成功も取消しも断定しない。本人による再照会に加え、毎分の確認と日次の停止前に未保全分を各回最大2件ずつ保全する。残りがあれば受付と日次処理は停止する。応答が失われた場合は別のキーに再送できる。受領記録が破損した場合は上書きせず、独立照合する。
- 日次処理の停止前検査と毎分の確認では、無効化済みの会員も含めて未処理の明示申込をすべて調べる。無効化済みの会員に該当する申込がある場合も、毎分の確認と停止前検査では利用中の会員の申込を各回最大2件ずつ保全する。その後は必ず検査を失敗として扱い、受付を閉じ、APIを停止せず保守を延期する。隔離後の検査と手動復旧では、無効化済みの会員の申込が1件でもあれば保全前に停止する。原因を調査し、会員を自動的に再有効化しない。日次処理では保全サービスとの排他を取り、DB隔離後に全申込の受領記録を再検査する。ホストが本人識別子順に「本人識別子、半角空白、UTC申込時刻、改行」を連結してSHA256を計算し、`ARRAN_DELETION_SEALED_REQUESTS` で保守CLIに渡す。CLIはテーブルロック下で再計算する。不一致なら削除しない。停止中に未保全の申込が見つかった場合、同じDBの復旧手順で管理者がその申込も確認した後に限り、承認済みの `recover` が再保全できる。台帳に未記録の申込は次の日次処理に残す。

## 復元時の申込照合

1. 受付、保全ソケット、全書込処理を停止し、処理中のサービス終了と候補DBの隔離を確認する。最新の独立headと台帳全履歴を照合する。ジョブと別の管理用権限で `aws s3api list-object-versions --bucket "$BACKUP_BUCKET" --prefix "deletion-head/$ledger/requests/"` の全ページを取得する。キー、VersionId、削除マーカーを確認する。通常ジョブに読取権限を追加しない。
2. 各版を `get-object --version-id` と `--checksum-mode ENABLED` で取得し、暗号化・内容・SHA256・キー・バージョンと元ホストの受領記録を照合する。確認用の `probes/` は形式と内容が正しいものだけ除外する。異なるキーで本文が同一の再送は1件と数える。同じ本人識別子に異なる時刻、同じキーの複数版、削除マーカー、欠落、未知の形式、出所不明の記録があれば停止する。
3. 処理済みの本人識別子は台帳に照らして再削除を確認する。未処理分は元DBと復元候補DBで明示申込の本人識別子と時刻を双方向に照合する。バックアップ取得後の申込が復元候補に存在しない場合も、公開と自動削除を禁止する。S3だけから申込を作成せず、旧申込を変換しない。最新の元DBと独立記録から整合性を確認できる候補を用意し直す。元DBや証跡を失って照合できない場合も停止を維持する。
4. 公開前に一覧と独立headの最新性を再確認する。同意撤回と未確定の外部送信の照合も必要で、申込照合だけで `restore-cutover.sh` の停止を解除しない。

### 読み取り専用の照合コマンド

上記の停止と隔離を確認し、復元候補へ削除台帳を再適用した後に実行する。運用者のAWS CLI v2認証に、対象バケットの `s3:ListBucketVersions` と対象プレフィックスの `s3:GetObjectVersion` が必要となる。権限不足なら停止する。APIやジョブの認証は使わない。

新しい検査専用ディレクトリを作る。入力は検査を行う本人の所有とし、ディレクトリは0700、通常ファイルは0600にする。シンボリックリンクやハードリンクを使わない。受領記録は元ホストの `state/deletion-receipts/` の内容全体を、安全に取得した複製から転記する。欠落や未知のファイルは除外してはならない。検査用の複製は管理対象として保護し、ログやリポジトリに残さない。

```bash
set -eu
umask 077
audit_dir=$(mktemp -d)
audit_dir=$(cd "$audit_dir" && pwd -P)
mkdir "$audit_dir/receipts"
cp -R "$verified_receipt_copy"/. "$audit_dir/receipts/"
```

`review.json` は独立照合済みのheadと全履歴、復元時に別途保管した候補の識別情報から作る。次の例では `verified.json` にバケット名、所有AWSアカウント番号（12桁の文字列）、台帳ID、DynamoDB形式のhead、承認対象の復元先DB名 `CandidateDatabase`、復元時に発行した小文字16進32桁の `CandidateID` とDBのOID `CandidateOID`（整数1〜4294967295）を保存し、`owners.json` に連番順の本人識別子をJSON配列で保存してある。削除済みが0件なら空配列を使う。元DB、復元候補、検査対象の申込オブジェクトから削除済みの一覧を推測しない。コマンドは台帳の連番順にdigestを再計算し、両DBの適用件数と適用済み識別子のハッシュも検査する。独立照合の真正性は別途確認する。

```bash
jq -e --slurpfile owners owners.json '
  if ($owners | length) != 1 then error("invalid owner inventory") else
  {Bucket, AccountId, LedgerId, CandidateDatabase, CandidateID, CandidateOID,
   Position: (.Head.position.N | tonumber),
   Digest: .Head.digest.S, DeletedOwners: $owners[0]} end' verified.json > "$audit_dir/review.json"
```

書き込みを停止した元DBと隔離済みの復元候補DBに対し、次のSQLを読み取り権限のある保守用接続から実行する。接続先はあらかじめ照合したPostgreSQLのサービス設定を使う。元DBは `arran` とし、`source.json` の `CandidateID` と `CandidateOID` はいずれもJSONのnullとする。候補は `arran_restore_` で始まる別DBとする。`candidate.json` の `Database`、`CandidateID`、`CandidateOID` のすべてが事前確認した値と一致することを要求する。候補の抽出結果から承認値を作らない。候補IDは接続時の設定に依存せず、DB全体の設定を読む。両DBとも `arran_runtime` にCONNECT権限が残っていれば抽出結果は空になり、検査を通過できない。無効化済みの会員や所有者不明の申込を除外せず、該当すれば検査を失敗させる。

```bash
cat > "$audit_dir/snapshot.sql" <<'SQL'
BEGIN READ ONLY;
SELECT json_build_object(
  'Database', current_database(), 'LedgerId', ledger_id,
  'CandidateOID', CASE WHEN current_database() <> 'arran' THEN d.oid::bigint END,
  'CandidateID', (
    SELECT substr(setting, length('arran.recovery_candidate_id=') + 1)
    FROM pg_catalog.pg_db_role_setting s CROSS JOIN LATERAL unnest(s.setconfig) AS entry(setting)
    WHERE s.setdatabase=d.oid AND s.setrole=0
      AND starts_with(setting, 'arran.recovery_candidate_id=')
  ),
  'AppliedCount', applied_count, 'AppliedDigest', applied_digest,
  'Pending', COALESCE((
    SELECT json_agg(json_build_object(
      'OwnerId', CASE WHEN u.is_active THEN u.evidence_owner_id END,
      'RequestedAt', to_char(w.requested_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
    ) ORDER BY w.user_id)
    FROM public.withdrawal_requests w LEFT JOIN public.users u ON u.id=w.user_id
    WHERE w.deletion_requested AND w.completed_at IS NULL
  ), '[]'::json)
) FROM public.account_deletion_binding CROSS JOIN pg_catalog.pg_database d
WHERE singleton AND d.datname=current_database()
  AND NOT has_database_privilege('arran_runtime',d.oid,'CONNECT');
COMMIT;
SQL
PGSERVICE=original psql -XAtq -v ON_ERROR_STOP=1 -f "$audit_dir/snapshot.sql" > "$audit_dir/source.json"
PGSERVICE=isolated_candidate psql -XAtq -v ON_ERROR_STOP=1 -f "$audit_dir/snapshot.sql" > "$audit_dir/candidate.json"
python3 -I /opt/arran/audit_deletion_requests.py "$audit_dir"
```

コマンドは東京リージョンの対象バケットの所有者を指定し、申込プレフィックスの全版をページごとに確認する。取得した版の照合後、全版の一覧を再取得してから入力を再読する。照合中のファイルの置き換えは禁止する。照合成功時は版の総数、未処理件数、削除済み件数だけを表示する。失敗時は公開と自動削除を停止したまま、入力元、権限、履歴を再確認する。照合前後の一致は書き込み停止の代わりにならない。DBの全関連行の削除確認、他の証跡の確認と公開直前の再照合も必要となる。このコマンドは受付、公開、切替、削除を行わない。
