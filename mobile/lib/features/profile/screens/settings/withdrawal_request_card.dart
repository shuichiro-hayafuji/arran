import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../../../shared/widgets/app_information.dart' show deletionSchedule;
import '../../../../core/network/api_client.dart' show ApiException;

import '../../repository/withdrawal_request_repository.dart';
import '../../../session/provider/session_provider.dart';

class WithdrawalRequestCard extends ConsumerStatefulWidget {
  const WithdrawalRequestCard({super.key});
  @override
  ConsumerState<WithdrawalRequestCard> createState() =>
      _WithdrawalRequestCardState();
}

class _WithdrawalRequestCardState extends ConsumerState<WithdrawalRequestCard> {
  bool busy = false;
  bool accepted = false;
  String? error;
  String? issued;

  Future<void> submit() async {
    if (busy ||
        accepted ||
        ref.read(withdrawalRequestProvider).asData?.value.canSubmit != true)
      return;
    final generation = authSession.generation;
    setState(() => busy = true);
    final confirmed = await showDialog<bool>(
      context: context,
      builder: (context) => AlertDialog(
        scrollable: true,
        title: const Text('退会とデータ削除を申し込む'),
        content: const Text(
          'アカウントと、相談履歴や取引データを含む関連データの削除を申し込みます。削除したデータは元に戻せません。受付後は取り消せません。申し込みますか？',
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.pop(context, false),
            child: const Text('戻る'),
          ),
          FilledButton(
            onPressed: () => Navigator.pop(context, true),
            child: const Text('申し込む'),
          ),
        ],
      ),
    );
    if (!mounted) return;
    if (confirmed != true ||
        generation != authSession.generation ||
        ref.read(withdrawalRequestProvider).asData?.value.canSubmit != true) {
      setState(() => busy = false);
      return;
    }
    setState(() => error = null);
    try {
      final receipt = await ref
          .read(withdrawalRequestRepositoryProvider)
          .submit(generation);
      if (mounted && generation == authSession.generation) {
        setState(() {
          accepted = true;
          issued = receipt;
        });
      }
    } on ApiException catch (e) {
      if (mounted && generation == authSession.generation) {
        setState(
          () => error = e.statusCode == 409
              ? '現在の状態では退会とデータ削除を申し込めません。お問い合わせください。'
              : '申し込み結果を確認できません。状態を再確認してください。',
        );
      }
    } catch (_) {
      if (mounted && generation == authSession.generation)
        setState(() => error = '申し込み結果を確認できません。状態を再確認してください。');
    } finally {
      if (mounted && generation == authSession.generation) {
        setState(() => busy = false);
        ref.invalidate(withdrawalRequestProvider);
      }
    }
  }

  @override
  Widget build(BuildContext context) {
    final state = ref.watch(withdrawalRequestProvider);
    final receipt = state.asData?.value.receipt ?? issued;
    return Card(
      child: Padding(
        padding: const EdgeInsets.all(16),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Text('退会とデータ削除', style: Theme.of(context).textTheme.titleMedium),
            const SizedBox(height: 8),
            const Text(
              '退会と同時に、アカウントと相談履歴、取引データなどの削除を申し込みます。受付後は新しい相談と外部AIへの送信を停止します。削除したデータは元に戻せません。',
            ),
            const Text(deletionSchedule),
            const Text(
              '受付後に表示される受付番号を控えてください。ログイン画面の「削除完了の確認」で使います。番号を紛失した場合はサポートにお問い合わせください。',
            ),
            const Text('お問い合わせ'),
            const SelectableText('spendablepartner@gmail.com'),
            if (error != null && state.value?.requested != true) Text(error!),
            if (receipt == null &&
                state.asData?.value.deletionRequested == true)
              const Text('受付番号が表示されない場合は、サポートにお問い合わせください。'),
            if (receipt != null) ...[
              const Text('受付番号は他の人に伝えないでください。'),
              SelectableText(receipt),
              TextButton.icon(
                icon: const Icon(Icons.copy),
                label: const Text('受付番号をコピー'),
                onPressed: () async {
                  final generation = authSession.generation;
                  String message;
                  try {
                    await Clipboard.setData(ClipboardData(text: receipt));
                    message = '受付番号をコピーしました。安全な場所に控えてください。';
                  } catch (_) {
                    message = 'コピーできませんでした。番号を選択して控えてください。';
                  }
                  if (context.mounted && generation == authSession.generation) {
                    ScaffoldMessenger.of(
                      context,
                    ).showSnackBar(SnackBar(content: Text(message)));
                  }
                },
              ),
            ],
            state.when(
              loading: () => const CircularProgressIndicator(),
              error: (_, __) => Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Text(
                    accepted
                        ? '申し込みの応答を受信しましたが、現在の状態を確認できません。再読み込みしてください。'
                        : '申し込み状況を確認できません。',
                  ),
                  TextButton(
                    onPressed: () => ref.invalidate(withdrawalRequestProvider),
                    child: const Text('再読み込み'),
                  ),
                ],
              ),
              data: (status) {
                if (status.deletionRequested) {
                  return const Text('退会とデータ削除の申し込みを受け付けました。削除の完了はまだ確認できません。');
                }
                if (accepted) {
                  return const Text('申し込みの応答を受信しましたが、現在の状態と一致しません。お問い合わせください。');
                }
                if (status.requested) {
                  return const Text('退会は申し込み済みです。データ削除の受付は確認できません。お問い合わせください。');
                }
                if (!status.canSubmit) {
                  return const Text('現在、退会とデータ削除の申し込みを受け付けていません。お問い合わせください。');
                }
                return FilledButton(
                  onPressed: busy ? null : submit,
                  child: const Text('退会とデータ削除を申し込む'),
                );
              },
            ),
          ],
        ),
      ),
    );
  }
}
