import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:dio/dio.dart' show Options;
import '../../../core/network/api_client.dart';
import '../../../shared/utils/json_parsing.dart';

final withdrawalRequestRepositoryProvider =
    Provider<WithdrawalRequestRepository>(
      (ref) =>
          WithdrawalRequestRepository(ref.watch(authorizedApiClientProvider)),
    );
final withdrawalRequestProvider = FutureProvider.autoDispose<WithdrawalStatus>(
  (ref) => ref.watch(withdrawalRequestRepositoryProvider).get(),
);

class WithdrawalStatus {
  const WithdrawalStatus({
    required this.requested,
    required this.accepting,
    required this.deletionSupported,
    required this.deletionRequested,
  });
  final bool requested;
  final bool accepting;
  final bool deletionSupported;
  final bool deletionRequested;
  bool get canSubmit => accepting && deletionSupported && !requested;
}

class WithdrawalRequestRepository {
  const WithdrawalRequestRepository(this._client);
  final ApiClient _client;
  Future<WithdrawalStatus> get() async {
    final response = await _client.get('/withdrawal-request');
    final data = parseMap(response.data);
    final value = data['requested'];
    final accepting = data['accepting'];
    if (response.statusCode != 200 || value is! bool || accepting is! bool)
      throw const FormatException();
    final supported = data['deletion_supported'];
    final deletion = data['deletion_requested'];
    // 旧APIの退会受付だけではデータ削除を申し込めない。
    if ((data.containsKey('deletion_supported') && supported is! bool) ||
        (data.containsKey('deletion_requested') && deletion is! bool) ||
        (deletion == true && !value)) {
      throw const FormatException();
    }
    return WithdrawalStatus(
      requested: value,
      accepting: accepting,
      deletionSupported: supported == true,
      deletionRequested: deletion == true,
    );
  }

  Future<void> submit(int generation) async {
    final response = await _client.put(
      '/account-deletion-request',
      options: Options(extra: {expectedSessionGenerationKey: generation}),
    );
    final data = parseMap(response.data);
    if (response.statusCode != 200 ||
        data['requested'] != true ||
        data['deletion_requested'] != true) {
      throw const FormatException();
    }
  }
}
