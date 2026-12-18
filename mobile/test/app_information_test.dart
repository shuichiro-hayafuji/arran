import 'package:dio/dio.dart';
import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:spendable_today/core/network/api_client.dart';
import 'package:spendable_today/features/login/screens/login/login_screen.dart';
import 'package:spendable_today/features/profile/repository/ai_consent_repository.dart';
import 'package:spendable_today/features/profile/repository/withdrawal_request_repository.dart';
import 'package:spendable_today/features/profile/screens/settings/settings_screen.dart';
import 'package:spendable_today/features/session/provider/session_provider.dart';

import 'session_test.dart' show MemoryStorage;

void main() {
  for (final login in [true, false]) {
    testWidgets(
      'offline privacy and support from ${login ? "login" : "settings"}',
      (tester) async {
        tester.view.physicalSize = const Size(340, 680);
        tester.view.devicePixelRatio = 1;
        addTearDown(tester.view.resetPhysicalSize);
        addTearDown(tester.view.resetDevicePixelRatio);
        final controller = SessionController(
          MemoryStorage(),
          apiClient: ApiClient(Dio()),
        );
        await controller.initialize();
        addTearDown(controller.dispose);
        await tester.pumpWidget(
          ProviderScope(
            overrides: [
              sessionControllerProvider.overrideWithValue(controller),
              aiConsentStatusProvider.overrideWith(
                (_) async => throw StateError('offline'),
              ),
              withdrawalRequestProvider.overrideWith(
                (_) async => throw StateError('offline'),
              ),
            ],
            child: MaterialApp(
              builder: (context, child) => MediaQuery(
                data: MediaQuery.of(
                  context,
                ).copyWith(textScaler: const TextScaler.linear(1.4)),
                child: child!,
              ),
              home: login
                  ? const LoginScreen()
                  : const Scaffold(body: SettingsScreen()),
            ),
          ),
        );
        await tester.pumpAndSettle();
        if (login) {
          expect(find.textContaining('管理者が発行したユーザー名'), findsOneWidget);
          expect(find.textContaining('招待制'), findsOneWidget);
          final check = find.text('削除完了の確認');
          await tester.ensureVisible(check);
          await tester.tap(check);
          await tester.pumpAndSettle();
          expect(find.textContaining('ログインは不要です'), findsOneWidget);
          await tester.tap(find.text('閉じる'));
          await tester.pumpAndSettle();
          await tester.enterText(find.byType(TextField).first, 'alice');
        }
        for (final title in ['プライバシーポリシー', 'サポート']) {
          final link = find.text(title);
          if (!login) {
            await tester.scrollUntilVisible(
              link,
              240,
              scrollable: find.byType(Scrollable).first,
            );
          }
          await tester.ensureVisible(link);
          await tester.pumpAndSettle();
          await tester.tap(link);
          await tester.pumpAndSettle();
          final dialog = find.byType(Dialog);
          expect(dialog, findsOneWidget);
          for (final notice in [
            'ログイン画面の「削除完了の確認」',
            '受付番号はメールで送らないでください',
            '照合に使う記録と受付番号のハッシュ値は、サービスの運用中は保管',
            'サービス終了後、削除前の情報を復元できるバックアップやスナップショットをすべて廃棄してから',
          ]) {
            expect(
              find.descendant(
                of: dialog,
                matching: find.textContaining(notice),
              ),
              findsOneWidget,
            );
          }
          if (title == 'プライバシーポリシー') {
            expect(find.textContaining('ご本人が同意した場合に限り'), findsOneWidget);
            expect(find.textContaining('ランダムな識別子、申込時刻'), findsOneWidget);
            expect(find.textContaining('OpenAIのAPI'), findsOneWidget);
          } else {
            expect(find.text('ログインできない'), findsOneWidget);
            expect(find.textContaining('取引明細は送らないでください'), findsOneWidget);
          }
          final email = find.descendant(
            of: dialog,
            matching: find.text('spendablepartner@gmail.com'),
          );
          await tester.ensureVisible(email);
          await tester.pumpAndSettle();
          expect(email.hitTestable(), findsOneWidget);
          await tester.tap(find.byType(CloseButton));
          await tester.pumpAndSettle();
          expect(dialog, findsNothing);
          expect(tester.takeException(), isNull);
        }
        if (login) expect(find.text('alice'), findsOneWidget);
      },
    );
  }
}
