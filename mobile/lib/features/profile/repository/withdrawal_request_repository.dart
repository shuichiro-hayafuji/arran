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
    this.receipt,
  });
  final bool requested;
  final bool accepting;
  final bool deletionSupported;
  final bool deletionRequested;
  final String? receipt;
  bool get canSubmit => accepting && deletionSupported && !requested;
}

class WithdrawalRequestRepository {
  const WithdrawalRequestRepository(this._client);
  final ApiClient _client;
  // An older server may not yet issue a receipt. Never attach a code
  // to a legacy withdrawal or silently accept malformed credentials.
  String? _receipt(Map<String, dynamic> data) {
    if (!data.containsKey('receipt')) return null;
    final code = data['receipt'];
    if (data['deletion_requested'] != true ||
        code is! String ||
        !RegExp(r'^[0-9a-f]{64}$').hasMatch(code)) {
      throw const FormatException();
    }
    return code;
  }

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
      receipt: _receipt(data),
    );
  }

  Future<String?> submit(int generation) async {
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
    return _receipt(data);
  }
}
