import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../../core/network/api_client.dart';
import '../../../shared/utils/json_parsing.dart';

final deletionStatusRepositoryProvider = Provider<DeletionStatusRepository>(
  (ref) => DeletionStatusRepository(ref.watch(publicApiClientProvider)),
);

class DeletionStatusRepository {
  const DeletionStatusRepository(this._client);
  final ApiClient _client;

  Future<bool> completed(String receipt) async {
    if (!RegExp(r'^[0-9a-f]{64}$').hasMatch(receipt)) {
      throw const FormatException();
    }
    final response = await _client.post(
      '/account-deletion-status',
      data: {'receipt': receipt},
    );
    final data = parseMap(response.data);
    final result = data['completed'];
    if (response.statusCode != 200 || result is! bool || data.length != 1) {
      throw const FormatException();
    }
    return result;
  }
}
