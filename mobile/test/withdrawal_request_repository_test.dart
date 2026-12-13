import 'package:dio/dio.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:spendable_today/core/network/api_client.dart';
import 'package:spendable_today/features/profile/repository/withdrawal_request_repository.dart';

class CapturingClient implements ApiClient {
  Options? captured;
  String? putPath;
  Map<String, dynamic> payload = {
    'requested': true,
    'deletion_requested': true,
  };
  @override
  Future<Response<dynamic>> get(
    String path, {
    Map<String, dynamic>? queryParameters,
  }) async {
    expect(path, '/withdrawal-request');
    return Response(
      requestOptions: RequestOptions(path: path),
      statusCode: 200,
      data: payload,
    );
  }

  @override
  Future<Response<dynamic>> put(
    String path, {
    Object? data,
    Options? options,
  }) async {
    putPath = path;
    captured = options;
    return Response(
      requestOptions: RequestOptions(path: path),
      statusCode: 200,
      data: payload,
    );
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

void main() {
  test('receipt belongs only to an accepted deletion', () async {
    final client = CapturingClient();
    final repo = WithdrawalRequestRepository(client);
    client.payload.addAll({'receipt': 'e' * 64, 'accepting': false});
    expect((await repo.get()).receipt, 'e' * 64);
    expect(await repo.submit(42), 'e' * 64);
    client.payload['deletion_requested'] = false;
    await expectLater(repo.get(), throwsFormatException);
    client.payload['deletion_requested'] = true;
    client.payload['receipt'] = 'e' * 65;
    await expectLater(repo.get(), throwsFormatException);
    await expectLater(repo.submit(42), throwsFormatException);
  });
  test('legacy status cannot enable deletion or confirm acceptance', () async {
    final client = CapturingClient()
      ..payload = {'requested': false, 'accepting': true};
    final repo = WithdrawalRequestRepository(client);
    expect((await repo.get()).canSubmit, isFalse);
    client.payload['deletion_supported'] = true;
    expect((await repo.get()).canSubmit, isTrue);
    client.payload = {'requested': true, 'accepting': true};
    expect((await repo.get()).deletionRequested, isFalse);
    await expectLater(repo.submit(42), throwsFormatException);
    client.payload['deletion_requested'] = true;
    expect((await repo.get()).deletionRequested, isTrue);
    client.payload['requested'] = false;
    await expectLater(repo.get(), throwsFormatException);
    await expectLater(repo.submit(42), throwsFormatException);
  });
  test('request carries the originating session generation', () async {
    final client = CapturingClient();
    await WithdrawalRequestRepository(client).submit(42);
    expect(client.putPath, '/account-deletion-request');
    expect(client.captured?.extra?[expectedSessionGenerationKey], 42);
  });
}
