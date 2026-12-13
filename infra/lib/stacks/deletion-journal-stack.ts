import * as cdk from 'aws-cdk-lib';
import { CfnTable } from 'aws-cdk-lib/aws-dynamodb';
import { CfnManagedPolicy } from 'aws-cdk-lib/aws-iam';
import { Construct } from 'constructs';

interface DeletionJournalProps extends cdk.StackProps {
  readonly ledgerId: string;
}

export class DeletionJournalStack extends cdk.Stack {
  constructor(scope: Construct, id: string, props: DeletionJournalProps) {
    const { ledgerId, ...stackProps } = props;
    if (props.env?.region !== 'ap-northeast-1' || !/^[0-9]{12}$/.test(props.env.account ?? '')) {
      throw new Error('Set CDK_DEFAULT_ACCOUNT and target ap-northeast-1');
    }
    if (typeof ledgerId !== 'string' || !/^[0-9a-f]{32}$/.test(ledgerId)) {
      throw new Error('deletionLedgerId must be a 32-character lowercase hex identifier');
    }
    super(scope, id, stackProps);
    // Omit SSESpecification to use the default AWS owned key.
    const table = new CfnTable(this, 'DeletionJournal', {
      tableName: 'arran-production-deletion-journal',
      billingMode: 'PAY_PER_REQUEST',
      tableClass: 'STANDARD',
      attributeDefinitions: ['pk', 'sk'].map(attributeName => ({ attributeName, attributeType: 'S' })),
      keySchema: [{ attributeName: 'pk', keyType: 'HASH' }, { attributeName: 'sk', keyType: 'RANGE' }],
      pointInTimeRecoverySpecification: { pointInTimeRecoveryEnabled: true },
      deletionProtectionEnabled: true,
    });
    table.applyRemovalPolicy(cdk.RemovalPolicy.RETAIN, { applyToUpdateReplacePolicy: true });

    const records = 'records#' + ledgerId;
    const lock = 'lock#' + ledgerId;
    const allow = (actions: string[], keys?: string[], transactional = false) => ({
      Effect: 'Allow',
      Action: actions.map(action => 'dynamodb:' + action),
      Resource: table.attrArn,
      ...(keys ? { Condition: {
        'ForAllValues:StringEquals': { 'dynamodb:LeadingKeys': keys },
        ...(transactional ? { 'ForAnyValue:StringEquals': { 'dynamodb:EnclosingOperation': ['TransactWriteItems'] } } : {}),
        Null: { 'dynamodb:LeadingKeys': 'false' },
      } } : {}),
    });
    // Transactions authorize their constituent actions. Only the lock is disposable.
    const policy = new CfnManagedPolicy(this, 'DeletionJournalJobPolicy', {
      policyDocument: {
        Version: '2012-10-17',
        Statement: [
          allow(['DescribeTable', 'DescribeContinuousBackups']),
          allow(['Query'], [records]),
          allow(['GetItem', 'ConditionCheckItem', 'PutItem', 'DeleteItem'], [lock]),
          allow(['PutItem'], [records], true),
        ],
      },
    });
    new cdk.CfnOutput(this, 'JournalTableArn', { value: table.attrArn });
    new cdk.CfnOutput(this, 'JournalJobPolicyArn', { value: policy.ref });
  }
}
