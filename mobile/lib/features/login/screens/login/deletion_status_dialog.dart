import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../../../../app/constants/space_theme.dart';
import 'deletion_status_view_model.dart';

class DeletionStatusDialog extends ConsumerStatefulWidget {
  const DeletionStatusDialog({super.key});

  @override
  ConsumerState<DeletionStatusDialog> createState() =>
      _DeletionStatusDialogState();
}

class _DeletionStatusDialogState extends ConsumerState<DeletionStatusDialog> {
  final _code = TextEditingController();
  bool _overLimit = false;

  TextEditingValue _limitReceipt(
    TextEditingValue oldValue,
    TextEditingValue next,
  ) {
    final overLimit = next.text.length > 64;
    if (_overLimit != overLimit) {
      setState(() => _overLimit = overLimit);
    }
    // A prefix or a previous receipt must not survive a rejected paste.
    return overLimit ? TextEditingValue.empty : next;
  }

  @override
  void dispose() {
    _code.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    final check = ref.watch(deletionStatusProvider);
    final busy = check == DeletionCheck.checking;
    final message = switch (_overLimit ? DeletionCheck.invalid : check) {
      DeletionCheck.idle => null,
      DeletionCheck.checking => '確認中です。',
      DeletionCheck.invalid => '受付番号は半角の数字と英小文字（a〜f）で64文字です。',
      DeletionCheck.completed =>
        'アプリ上のアカウントと関連データの削除が完了しました。バックアップには削除前の情報が残る場合があります。',
      DeletionCheck.unconfirmed => '削除の完了を確認できません。番号を確かめ、時間をおいて再度お試しください。',
      DeletionCheck.limited => '照会が集中しています。1分ほど待ってから再度お試しください。',
      DeletionCheck.failed => '照会できませんでした。通信状況を確認して再度お試しください。',
    };
    return AlertDialog(
      scrollable: true,
      title: const Text('削除完了の確認'),
      content: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          const Text('退会の受付番号を入力してください。ログインは不要です。'),
          AppSpace.syL,
          TextField(
            controller: _code,
            enabled: !busy,
            inputFormatters: [TextInputFormatter.withFunction(_limitReceipt)],
            decoration: const InputDecoration(labelText: '受付番号'),
            autocorrect: false,
            enableSuggestions: false,
            enableIMEPersonalizedLearning: false,
            obscureText: true,
            onChanged: (_) {
              if (check != DeletionCheck.idle)
                ref.invalidate(deletionStatusProvider);
            },
          ),
          if (message != null) ...[
            AppSpace.syM,
            Semantics(liveRegion: true, child: Text(message)),
          ],
          AppSpace.syL,
          const Text('番号を紛失した場合はサポートにお問い合わせください。受付番号は他の人に伝えないでください。'),
          const SelectableText('spendablepartner@gmail.com'),
        ],
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('閉じる'),
        ),
        ValueListenableBuilder<TextEditingValue>(
          valueListenable: _code,
          builder: (context, value, _) => FilledButton(
            onPressed: busy || _overLimit || value.text.trim().isEmpty
                ? null
                : () async {
                    await ref
                        .read(deletionStatusProvider.notifier)
                        .dispatch(CheckDeletion(_code.text));
                  },
            child: const Text('確認する'),
          ),
        ),
      ],
    );
  }
}
