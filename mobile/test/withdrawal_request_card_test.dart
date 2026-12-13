import 'package:flutter/services.dart';
import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:spendable_today/features/profile/repository/withdrawal_request_repository.dart';
import 'package:spendable_today/features/profile/screens/settings/withdrawal_request_card.dart';

class FakeWithdrawalRepository implements WithdrawalRequestRepository {
  bool requested = false;
  bool lostResponse = false;
  bool failStatusAfterSubmit = false;
  bool accepting = true;
  bool deletionRequested = false;
  bool deletionSupported = true;
  int submissions = 0;
  int? sentGeneration;
  @override
  Future<WithdrawalStatus> get() async {
    if (requested && failStatusAfterSubmit)
      throw StateError('status unavailable');
    return WithdrawalStatus(
      requested: requested,
      accepting: accepting,
      deletionRequested: deletionRequested,
      deletionSupported: deletionSupported,
      receipt: deletionRequested ? "a" * 64 : null,
    );
  }

  @override
  Future<String?> submit(int generation) async {
    submissions++;
    deletionRequested = true;
    sentGeneration = generation;
    requested = true;
    if (lostResponse) throw StateError('response lost');
    return 'a' * 64;
  }
}

void main() {
  testWidgets('legacy intake alone cannot accept deletion', (tester) async {
    final repository = FakeWithdrawalRepository()..deletionSupported = false;
    await tester.pumpWidget(
      ProviderScope(
        overrides: [
          withdrawalRequestRepositoryProvider.overrideWithValue(repository),
        ],
        child: const MaterialApp(home: Scaffold(body: WithdrawalRequestCard())),
      ),
    );
    await tester.pumpAndSettle();
    expect(find.text('spendablepartner@gmail.com'), findsOneWidget);
    expect(find.text('退会とデータ削除を申し込む'), findsNothing);
    expect(repository.submissions, 0);
  });
  testWidgets('double tap opens one confirmation and cancel sends nothing', (
    tester,
  ) async {
    final repository = FakeWithdrawalRepository();
    await tester.pumpWidget(
      ProviderScope(
        overrides: [
          withdrawalRequestRepositoryProvider.overrideWithValue(repository),
        ],
        child: const MaterialApp(home: Scaffold(body: WithdrawalRequestCard())),
      ),
    );
    await tester.pumpAndSettle();
    for (final detail in [
      '毎日午前0時（日本時間）',
      '完了が遅れる場合',
      '受付後は取り消せません',
      '受付状況を再確認',
    ]) {
      expect(find.textContaining(detail), findsOneWidget);
    }
    final button = tester.widget<FilledButton>(find.byType(FilledButton));
    button.onPressed!();
    button.onPressed!();
    await tester.pumpAndSettle();
    expect(find.textContaining('削除を申し込みます。削除した'), findsOneWidget);
    expect(
      find.descendant(
        of: find.byType(AlertDialog),
        matching: find.textContaining('受付後は取り消せません'),
      ),
      findsOneWidget,
    );
    await tester.tap(find.text('戻る'));
    await tester.pumpAndSettle();
    expect(repository.submissions, 0);
    expect(find.byType(AlertDialog), findsNothing);
  });
  testWidgets('disabled intake hides the application button', (tester) async {
    final repository = FakeWithdrawalRepository()..accepting = false;
    await tester.pumpWidget(
      ProviderScope(
        overrides: [
          withdrawalRequestRepositoryProvider.overrideWithValue(repository),
        ],
        child: const MaterialApp(home: Scaffold(body: WithdrawalRequestCard())),
      ),
    );
    await tester.pumpAndSettle();
    expect(find.text('現在、退会とデータ削除の申し込みを受け付けていません。お問い合わせください。'), findsOneWidget);
    expect(find.text('退会とデータ削除を申し込む'), findsNothing);
    repository.requested = true;
    await tester.pumpWidget(
      ProviderScope(
        key: UniqueKey(),
        overrides: [
          withdrawalRequestRepositoryProvider.overrideWithValue(repository),
        ],
        child: const MaterialApp(home: Scaffold(body: WithdrawalRequestCard())),
      ),
    );
    await tester.pumpAndSettle();
    expect(
      find.text('退会は申し込み済みです。データ削除の受付は確認できません。お問い合わせください。'),
      findsOneWidget,
    );
  });
  testWidgets('confirmation and lost response preserve the recorded state', (
    tester,
  ) async {
    final repository = FakeWithdrawalRepository()..lostResponse = true;
    await tester.pumpWidget(
      ProviderScope(
        overrides: [
          withdrawalRequestRepositoryProvider.overrideWithValue(repository),
        ],
        child: const MaterialApp(
          home: Scaffold(
            body: SingleChildScrollView(child: WithdrawalRequestCard()),
          ),
        ),
      ),
    );
    await tester.pumpAndSettle();
    expect(find.textContaining('アカウントと相談履歴、取引データなどの削除'), findsOneWidget);
    await tester.tap(find.text('退会とデータ削除を申し込む'));
    await tester.pumpAndSettle();
    expect(repository.requested, false);
    await tester.tap(find.text('申し込む'));
    await tester.pumpAndSettle();
    expect(repository.requested, true);
    expect(repository.sentGeneration, isNotNull);
    expect(repository.submissions, 1);
    expect(find.text('退会とデータ削除を申し込む'), findsNothing);
    expect(find.text('退会とデータ削除の申し込みを受け付けました。削除の完了はまだ確認できません。'), findsOneWidget);
    expect(find.text('申し込み結果を確認できません。状態を再確認してください。'), findsNothing);
    expect(find.text('a' * 64), findsOneWidget);
    final messenger = tester.binding.defaultBinaryMessenger;
    Object? copy;
    messenger.setMockMethodCallHandler(SystemChannels.platform, (call) async {
      if (call.method == 'Clipboard.setData') copy = call.arguments;
      return null;
    });
    addTearDown(
      () => messenger.setMockMethodCallHandler(SystemChannels.platform, null),
    );
    final button = find.text('受付番号をコピー');
    await tester.ensureVisible(button);
    await tester.tap(button);
    await tester.pump();
    expect(copy, {'text': 'a' * 64});
  });
  testWidgets('confirmed response and failed status do not contradict', (
    tester,
  ) async {
    final repository = FakeWithdrawalRepository()..failStatusAfterSubmit = true;
    await tester.pumpWidget(
      ProviderScope(
        overrides: [
          withdrawalRequestRepositoryProvider.overrideWithValue(repository),
        ],
        child: const MaterialApp(
          home: Scaffold(
            body: SingleChildScrollView(child: WithdrawalRequestCard()),
          ),
        ),
      ),
    );
    await tester.pumpAndSettle();
    await tester.tap(find.text('退会とデータ削除を申し込む'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('申し込む'));
    await tester.pumpAndSettle();
    expect(
      find.text('申し込みの応答を受信しましたが、現在の状態を確認できません。再読み込みしてください。'),
      findsOneWidget,
    );
    expect(find.text('a' * 64), findsOneWidget);
    expect(find.text('退会とデータ削除の申し込みを受け付けました。削除の完了はまだ確認できません。'), findsNothing);
  });
}
