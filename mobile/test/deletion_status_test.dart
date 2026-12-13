import 'package:dio/dio.dart';
import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:spendable_today/core/network/api_client.dart';
import 'package:spendable_today/features/login/screens/login/deletion_status_dialog.dart';

class StatusClient implements ApiClient {
  final calls = <String>[];
  Object? sent;
  Object result = false;
  @override
  Future<Response<dynamic>> post(
    String path, {
    Object? data,
    Options? options,
  }) async {
    calls.add(path);
    sent = data;
    if (result is ApiException) throw result;
    return Response(
      requestOptions: RequestOptions(path: path),
      statusCode: 200,
      data: {'completed': result},
    );
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

void main() {
  testWidgets(
    'completion requires an explicit positive response for the submitted receipt',
    (tester) async {
      final client = StatusClient();
      await tester.pumpWidget(
        ProviderScope(
          overrides: [publicApiClientProvider.overrideWithValue(client)],
          child: const MaterialApp(
            home: Scaffold(body: DeletionStatusDialog()),
          ),
        ),
      );
      final field = find.byType(TextField);
      expect(tester.widget<TextField>(field).obscureText, isTrue);
      Future<void> check(String code) async {
        await tester.enterText(field, code);
        await tester.pumpAndSettle();
        expect(find.textContaining('削除が完了しました'), findsNothing);
        await tester.tap(find.text('確認する'));
        await tester.pumpAndSettle();
      }

      await check('x' * 64);
      Future<void> rejectPaste(String input) async {
        final before = client.calls.length;
        await tester.enterText(field, input);
        await tester.pumpAndSettle();
        expect(tester.widget<TextField>(field).controller!.text, isEmpty);
        expect(
          tester.widget<FilledButton>(find.byType(FilledButton)).onPressed,
          isNull,
        );
        expect(find.textContaining('削除が完了しました'), findsNothing);
        expect(client.calls.length, before);
      }

      await rejectPaste('b' * 65);
      expect(find.textContaining('64文字'), findsOneWidget);
      expect(client.calls, isEmpty);
      await check('a' * 64);
      expect(client.calls, ['/account-deletion-status']);
      expect(client.sent, {'receipt': 'a' * 64});
      expect(find.textContaining('削除の完了を確認できません'), findsOneWidget);
      client.result = true;
      await check('b' * 64);
      expect(find.textContaining('削除が完了しました'), findsOneWidget);
      await rejectPaste('c' * 100000);
      expect(client.sent, {'receipt': 'b' * 64});
      expect(find.textContaining('64文字'), findsOneWidget);
      client.result = 'true';
      await check('c' * 64);
      expect(find.textContaining('照会できませんでした'), findsOneWidget);
      client.result = const ApiException('rate limit', statusCode: 429);
      await check('d' * 64);
      expect(find.textContaining('1分ほど'), findsOneWidget);
    },
  );
}
