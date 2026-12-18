import 'package:flutter/material.dart';

import '../../app/constants/space_theme.dart';
import 'section_title.dart';

const deletionSchedule =
    '受付後は取り消せません。毎日午前0時（日本時間）に、それより前に受け付けた申し込みを処理します。'
    '通信障害や送信中の処理の確認により、完了が遅れる場合があります。'
    '申し込み結果が分からないときは、設定で受付状況を再確認してください。';

const _deletionLookup =
    '受付後に表示される受付番号を安全な場所に控えてください。ログイン画面の「削除完了の確認」で番号を入力すると、ログインせずに結果を確認できます。番号を紛失した場合は、下記の窓口にお問い合わせください。受付番号はメールで送らないでください。';

const _deletionRetention =
    '復元時の照合に使う記録と受付番号のハッシュ値は、サービスの運用中は保管します。'
    'サービス終了後、削除前の情報を復元できるバックアップやスナップショットをすべて廃棄してから、これらの記録を削除します。';

const _privacy = [
  (
    'アカウントと認証情報',
    '支出管理AIでは、本人確認とログイン状態の管理にアカウント情報を使います。パスワードはハッシュ化してサーバーに保存します。',
  ),
  (
    '相談と支出の情報',
    '相談文、回答、購入予定や実績などを、相談への回答、履歴の表示、関連する相談の参照に使います。CSVを取り込む場合は、明細情報を内容の確認や支出の記録に使います。',
  ),
  ('端末に保存する情報', 'ログイン状態を維持するための情報と、処理結果の確認に必要な一部の情報を端末に保存します。'),
  (
    '利用状況とお問い合わせ',
    '相談の利用回数や処理状況を、利用上限の管理やサービスの運用に使います。お問い合わせで受け取った情報は、回答や調査に使います。',
  ),
  (
    '外部AIへの送信',
    'ご本人が同意した場合に限り、支出相談への回答、月次レビューの作成、次の相談に使う情報の整理に必要な情報をOpenAIのAPIに送信します。'
        '\n\n相談文、過去の会話や回答、保存した記憶、プロフィール、家計の集計、取引の日付・金額・分類、購入予定と実績、判断の理由や評価、関連する相談の識別子や日時などが対象です。CSVファイル自体は送りません。自由記入欄の内容も送るため、氏名、口座番号、パスワードなどは入力しないでください。'
        '\n\nデータは日本国外で処理される場合があります。モデルの学習向けにデータを共有せず、回答をAPIに保存しない設定を使います。OpenAIは不正利用の監視のため、入力や回答を含むログを通常最大30日間保持することがあります。法令や安全上の理由で長くなる場合があります。',
  ),
  (
    '同意の撤回と再開',
    '同意しない場合はAIを使う機能を利用できません。設定の「外部AIへの送信」でいつでも同意を撤回できます。撤回後は新たな送信を停止します。再び同意すると利用を再開できます。撤回だけでは、すでに送った情報やアカウント、保存済みの情報は削除されません。',
  ),
  (
    '保存と削除',
    '利用中は、相談や家計の履歴を継続して参照できるようサーバーに保存します。設定で「退会とデータ削除」を申し込むと、新しい相談と外部AIへの送信を停止し、アカウント、プロフィール、相談履歴、記憶、取引明細、CSVの取込記録、ログイン情報などを削除します。\n\n$deletionSchedule\n\n$_deletionLookup',
  ),
  (
    'バックアップと復元',
    '障害復旧用のデータベースのバックアップには削除前の情報が残る場合があります。通常は作成から7日後に期限を迎え、旧版は旧版になってから1日後に削除の対象になります。実際の削除には時間がかかる場合があります。サーバーのスナップショットは別に管理します。'
        '\n\n復元時に申し込みの見落としや削除済みデータの再利用を防ぐため、照合に必要なランダムな識別子、申込時刻、処理順、検証用の値を別に保管します。削除台帳に氏名、相談内容、取引明細は記録しません。\n\n削除完了の照会には、受付番号から計算したハッシュ値を削除後も保管します。受付番号を知っている人は、ログインせずにアプリ上のアカウントと関連データの削除が完了したかどうかを確認できます。'
        '\n\n$_deletionRetention',
  ),
  ('運営者とお問い合わせ', 'Shuichiro Hayafuji\n個人情報の取り扱いについては、下記の窓口にお問い合わせください。'),
];

const _support = [
  (
    'ログインできない',
    '支出管理AIは招待制です。管理者が発行したユーザー名とパスワードが必要です。パスワードが分からない場合や、入力し直してもログインできない場合は、下記の窓口にお問い合わせください。',
  ),
  (
    '相談を送信・保存できない',
    '通信状況とアプリのメッセージを確認してください。外部AIへの送信について説明が表示されたら、内容を確認し、同意して相談を続けるか選んでください。',
  ),
  (
    '退会とデータ削除',
    '設定で「退会とデータ削除」を開き、削除対象を確認して申し込んでください。退会と同時にアカウント、相談履歴、取引明細などの削除も申し込みます。アプリを端末から削除しただけでは退会できません。\n\n$deletionSchedule\n\n受付時点では削除は完了していません。$_deletionLookup'
        '\n\n完了の表示はアプリ上のアカウントと関連データの削除を示します。$_deletionRetention',
  ),
  (
    'お問い合わせ',
    '使い方、不具合、アカウントの利用停止、相談履歴や取引記録の取り扱いについてご相談いただけます。'
        '\n\n不具合の場合は、端末の機種、iOSとアプリのバージョン、問題が起きたときの操作と表示されたメッセージをお知らせください。パスワード、口座番号、取引明細は送らないでください。',
  ),
];

class AppInformationLinks extends StatelessWidget {
  const AppInformationLinks({super.key});

  @override
  Widget build(BuildContext context) => Wrap(
    alignment: WrapAlignment.center,
    children: [
      for (final (title, sections) in const [
        ('プライバシーポリシー', _privacy),
        ('サポート', _support),
      ])
        TextButton(
          onPressed: () async {
            await showDialog<void>(
              context: context,
              useSafeArea: false,
              builder: (context) => _InformationDialog(title, sections),
            );
          },
          child: Text(title),
        ),
    ],
  );
}

class _InformationDialog extends StatelessWidget {
  const _InformationDialog(this.title, this.sections);
  final String title;
  final List<(String, String)> sections;

  @override
  Widget build(BuildContext context) => Dialog.fullscreen(
    child: SafeArea(
      child: Column(
        children: [
          Row(
            children: [
              const CloseButton(),
              Expanded(
                child: Text(
                  title,
                  style: Theme.of(context).textTheme.titleLarge,
                ),
              ),
            ],
          ),
          Expanded(
            child: SingleChildScrollView(
              padding: AppSpace.pXxl,
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  for (final (heading, body) in sections) ...[
                    Semantics(header: true, child: SectionTitle(heading)),
                    AppSpace.syM,
                    Text(body),
                    AppSpace.syXl,
                  ],
                  const SelectableText('spendablepartner@gmail.com'),
                ],
              ),
            ),
          ),
        ],
      ),
    ),
  );
}
