import * as cdk from 'aws-cdk-lib';
import { Template } from 'aws-cdk-lib/assertions';
import { DeletionJournalStack } from '../lib/stacks/deletion-journal-stack';

const ledgerId = 'abcd'.repeat(8);
function template(id = ledgerId, region = 'ap-northeast-1', account = '123456789012') {
  return Template.fromStack(new DeletionJournalStack(new cdk.App(), 'Journal', {
    env: { account, region }, ledgerId: id,
  }));
}

test('rejects invalid identity or target before synthesizing', () => {
  for (const id of ['', ledgerId.toUpperCase(), ledgerId + '*']) {
    expect(() => template(id)).toThrow(/deletionLedgerId/);
  }
  expect(() => template(ledgerId, 'us-east-1')).toThrow(/ap-northeast-1/);
  expect(() => template(ledgerId, 'ap-northeast-1', '')).toThrow(/CDK_DEFAULT_ACCOUNT/);
});

test('only an on-demand retained table and an unattached least-privilege policy', () => {
  const t = template();
  expect(Object.keys(t.toJSON().Resources)).toHaveLength(2);
  const [[tableId, table]] = Object.entries(t.findResources('AWS::DynamoDB::Table'));
  expect(table).toMatchObject({
    DeletionPolicy: 'Retain', UpdateReplacePolicy: 'Retain',
    Properties: {
      TableName: 'arran-production-deletion-journal',
      TableClass: 'STANDARD', BillingMode: 'PAY_PER_REQUEST',
      DeletionProtectionEnabled: true,
      PointInTimeRecoverySpecification: { PointInTimeRecoveryEnabled: true },
      AttributeDefinitions: ['pk', 'sk'].map(AttributeName => ({ AttributeName, AttributeType: 'S' })),
      KeySchema: [{ AttributeName: 'pk', KeyType: 'HASH' }, { AttributeName: 'sk', KeyType: 'RANGE' }],
    },
  });
  for (const field of ['TimeToLiveSpecification', 'SSESpecification', 'ProvisionedThroughput', 'StreamSpecification']) {
    expect(table.Properties).not.toHaveProperty(field);
  }
  const [policy] = Object.values(t.findResources('AWS::IAM::ManagedPolicy'));
  const resource = { 'Fn::GetAtt': [tableId, 'Arn'] };
  const keys = (...values: string[]) => ({
    'ForAllValues:StringEquals': { 'dynamodb:LeadingKeys': values },
    Null: { 'dynamodb:LeadingKeys': 'false' },
  });
  expect(policy.Properties).toEqual({
    PolicyDocument: { Version: '2012-10-17', Statement: [
      { Effect: 'Allow', Resource: resource, Action: ['dynamodb:DescribeTable', 'dynamodb:DescribeContinuousBackups'] },
      { Effect: 'Allow', Resource: resource, Action: ['dynamodb:Query'], Condition: keys('records#' + ledgerId) },
      { Effect: 'Allow', Resource: resource, Action: ['dynamodb:GetItem', 'dynamodb:ConditionCheckItem', 'dynamodb:PutItem', 'dynamodb:DeleteItem'],
        Condition: keys('lock#' + ledgerId) },
      { Effect: 'Allow', Resource: resource, Action: ['dynamodb:PutItem'], Condition: {
        ...keys('records#' + ledgerId), 'ForAnyValue:StringEquals': { 'dynamodb:EnclosingOperation': ['TransactWriteItems'] },
      } },
    ] },
  });
});
