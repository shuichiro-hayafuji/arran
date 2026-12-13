import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../../../core/network/api_exception.dart';
import '../../../../shared/presentation/mvi.dart';
import '../../repository/deletion_status_repository.dart';

enum DeletionCheck {
  idle,
  checking,
  invalid,
  completed,
  unconfirmed,
  limited,
  failed,
}

class CheckDeletion implements MviIntent {
  const CheckDeletion(this.receipt);
  final String receipt;
}

final deletionStatusProvider =
    StateNotifierProvider.autoDispose<DeletionStatusViewModel, DeletionCheck>(
      (ref) =>
          DeletionStatusViewModel(ref.watch(deletionStatusRepositoryProvider)),
    );

class DeletionStatusViewModel
    extends MviViewModel<DeletionCheck, CheckDeletion> {
  DeletionStatusViewModel(this._repository) : super(DeletionCheck.idle);
  final DeletionStatusRepository _repository;

  @override
  Future<void> dispatch(CheckDeletion intent) async {
    if (state == DeletionCheck.checking) return;
    final code = intent.receipt.trim();
    if (code.isEmpty) {
      state = DeletionCheck.idle;
      return;
    }
    if (!RegExp(r'^[0-9a-f]{64}$').hasMatch(code)) {
      state = DeletionCheck.invalid;
      return;
    }
    state = DeletionCheck.checking;
    try {
      final done = await _repository.completed(code);
      if (mounted)
        state = done ? DeletionCheck.completed : DeletionCheck.unconfirmed;
    } catch (error) {
      if (mounted) {
        state = error is ApiException && error.statusCode == 429
            ? DeletionCheck.limited
            : DeletionCheck.failed;
      }
    }
  }
}
