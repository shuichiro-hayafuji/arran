#!/usr/bin/env node
import * as cdk from 'aws-cdk-lib';
import { DeletionJournalStack } from '../lib/stacks/deletion-journal-stack';

const app = new cdk.App();
new DeletionJournalStack(app, 'ArranProductionDeletionJournal', {
  env: { account: process.env.CDK_DEFAULT_ACCOUNT, region: 'ap-northeast-1' },
  ledgerId: app.node.tryGetContext('deletionLedgerId'),
});
