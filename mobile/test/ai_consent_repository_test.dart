import 'dart:convert';
import 'dart:typed_data';

import 'package:dio/dio.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:spendable_today/core/network/api_client.dart';
import 'package:spendable_today/features/profile/repository/ai_consent_repository.dart';

class ConsentAdapter implements HttpClientAdapter {
  int code = 200;
  Map<String, dynamic> body = {};
  RequestOptions? lastRequest;
  @override
  Future<ResponseBody> fetch(
    RequestOptions options,
    Stream<Uint8List>? stream,
    Future<void>? cancelFuture,
  ) async {
    lastRequest = options;
    return ResponseBody.fromString(
      jsonEncode(body),
      code,
      headers: {
        Headers.contentTypeHeader: [Headers.jsonContentType],
      },
    );
  }

  @override
  void close({bool force = false}) {}
}

void main() {
  late ConsentAdapter adapter;
  late AiConsentRepository repository;
  setUp(() {
    adapter = ConsentAdapter();
    final dio = Dio(
      BaseOptions(
        baseUrl: 'https://example.invalid',
        followRedirects: false,
        validateStatus: (status) => status != null && status < 400,
      ),
    );
    dio.httpClientAdapter = adapter;
    repository = AiConsentRepository(ApiClient(dio));
  });

  test('redirects never confirm a grant or withdrawal', () async {
    for (final code in [301, 307]) {
      adapter.code = code;
      adapter.body = {'status': 'withdrawn'};
      await expectLater(
        repository.withdraw(generation: 1),
        throwsFormatException,
      );
      adapter.body = {'status': 'granted'};
      await expectLater(
        repository.grant('v1', generation: 1, consentGeneration: 0),
        throwsFormatException,
      );
      await expectLater(repository.get(), throwsFormatException);
    }
  });

  test('mutation requires the matching explicit success state', () async {
    adapter.body = {'status': 'granted'};
    await repository.grant('v1', generation: 1, consentGeneration: 0);
    await expectLater(
      repository.withdraw(generation: 1),
      throwsFormatException,
    );
    adapter.body = {'status': 'withdrawn'};
    await repository.withdraw(generation: 1);
    await expectLater(
      repository.grant('v1', generation: 1, consentGeneration: 0),
      throwsFormatException,
    );
  });

  test(
    'grant uses the displayed generation and rejects missing generation',
    () async {
      adapter.body = {
        'version': 'v1',
        'description': '説明',
        'granted': false,
        'withdrawal_pending': false,
        'generation': 7,
      };
      final status = await repository.get();
      expect(status.consentGeneration, 7);
      adapter.body = {'status': 'granted'};
      await repository.grant(
        status.version,
        generation: 1,
        consentGeneration: status.consentGeneration,
      );
      expect(adapter.lastRequest!.data, {'version': 'v1', 'generation': 7});
      adapter.body = {
        'version': 'v1',
        'description': '説明',
        'granted': false,
        'withdrawal_pending': false,
      };
      await expectLater(repository.get(), throwsFormatException);
    },
  );
}
