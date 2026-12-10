// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//      http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package awsutils

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ownerAccount      = "123456789012"
	otherOwnerAccount = "210987654321"
)

// subnetOwnedBy is one subnet in a DescribeSubnets response. The free-address count is set
// because GetVpcSubnets sorts on it and would panic on a nil.
func subnetOwnedBy(subnetID, owner string) ec2types.Subnet {
	free := int32(8)
	s := ec2types.Subnet{
		SubnetId:                aws.String(subnetID),
		AvailableIpAddressCount: &free,
	}
	if owner != "" {
		s.OwnerId = aws.String(owner)
	}
	return s
}

// ownerCache returns a cache wired to a mock EC2 that answers DescribeSubnets with these
// subnets, and the number of times it was asked.
func ownerCache(t *testing.T, subnets []ec2types.Subnet, describeErr error) (*EC2InstanceMetadataCache, *int) {
	t.Helper()
	ctrl, mockEC2 := setup(t)
	t.Cleanup(ctrl.Finish)

	calls := 0
	out := &ec2.DescribeSubnetsOutput{Subnets: subnets}
	mockEC2.EXPECT().DescribeSubnets(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, _ *ec2.DescribeSubnetsInput, _ ...func(*ec2.Options)) (*ec2.DescribeSubnetsOutput, error) {
			calls++
			if describeErr != nil {
				return nil, describeErr
			}
			return out, nil
		}).AnyTimes()

	return &EC2InstanceMetadataCache{
		ec2SVC:           mockEC2,
		vpcID:            "vpc-0abcc2fe41543d2ea",
		availabilityZone: "us-west-2a",
	}, &calls
}

func TestTheVpcOwnerIsUnknownBeforeAnyDescribe(t *testing.T) {
	cache, calls := ownerCache(t, nil, nil)

	assert.Equal(t, "", cache.VpcOwnerID())
	assert.Equal(t, 0, *calls, "reading the owner never calls EC2")
}

func TestDescribingTheSubnetsLearnsTheVpcOwner(t *testing.T) {
	cache, _ := ownerCache(t, []ec2types.Subnet{
		subnetOwnedBy("subnet-0aaa000000000001", ownerAccount),
		subnetOwnedBy("subnet-0bbb000000000002", ownerAccount),
	}, nil)

	_, err := cache.GetVpcSubnets(context.Background())
	require.NoError(t, err)
	assert.Equal(t, ownerAccount, cache.VpcOwnerID())
}

// The owner of a subnet shared into this account is the account that shared it, which is the
// whole reason the account is reported rather than assumed.
func TestTheOwnerCanBeAnAccountOtherThanTheNodes(t *testing.T) {
	cache, _ := ownerCache(t, []ec2types.Subnet{
		subnetOwnedBy("subnet-0aaa000000000001", otherOwnerAccount),
	}, nil)

	require.NoError(t, learn(cache))
	assert.Equal(t, otherOwnerAccount, cache.VpcOwnerID())
}

// A subnet cannot belong to a different account than its VPC, so owners that disagree mean that
// no longer holds and neither answer is trusted.
func TestDisagreeingOwnersLeaveTheOwnerUnset(t *testing.T) {
	cache, _ := ownerCache(t, []ec2types.Subnet{
		subnetOwnedBy("subnet-0aaa000000000001", ownerAccount),
		subnetOwnedBy("subnet-0bbb000000000002", otherOwnerAccount),
	}, nil)

	require.NoError(t, learn(cache))
	assert.Equal(t, "", cache.VpcOwnerID())
}

func TestASubnetWithNoOwnerIsSkippedRatherThanTrusted(t *testing.T) {
	cache, _ := ownerCache(t, []ec2types.Subnet{
		subnetOwnedBy("subnet-0aaa000000000001", ""),
		subnetOwnedBy("subnet-0bbb000000000002", ownerAccount),
	}, nil)

	require.NoError(t, learn(cache))
	assert.Equal(t, ownerAccount, cache.VpcOwnerID(), "the subnet that did report an owner answers")
}

// Other callers of GetVpcSubnets keep arriving for as long as the node runs, so the owner is
// read off the response only while it is still unknown.
func TestTheOwnerIsReadOffTheSubnetsOnlyOnce(t *testing.T) {
	cache, _ := ownerCache(t, []ec2types.Subnet{
		subnetOwnedBy("subnet-0aaa000000000001", ownerAccount),
	}, nil)

	require.NoError(t, learn(cache))
	require.Equal(t, ownerAccount, cache.VpcOwnerID())

	// A later response disagreeing would unset the owner if it were read again.
	cache.rememberVpcOwner([]ec2types.Subnet{
		subnetOwnedBy("subnet-0aaa000000000001", ownerAccount),
		subnetOwnedBy("subnet-0bbb000000000002", otherOwnerAccount),
	})
	assert.Equal(t, ownerAccount, cache.VpcOwnerID(), "the stored owner stands")
}

func TestLearnVpcOwnerAsksEc2OnlyUntilItKnows(t *testing.T) {
	cache, calls := ownerCache(t, []ec2types.Subnet{
		subnetOwnedBy("subnet-0aaa000000000001", ownerAccount),
	}, nil)

	cache.LearnVpcOwner(context.Background())
	require.Equal(t, ownerAccount, cache.VpcOwnerID())
	require.Equal(t, 1, *calls)

	for i := 0; i < 5; i++ {
		cache.LearnVpcOwner(context.Background())
	}
	assert.Equal(t, 1, *calls, "the owner never changes, so one answer is enough")
}

// A failure is not remembered, so a throttle at startup costs one attempt rather than the
// node's whole lifetime.
func TestAFailedDescribeLeavesTheOwnerRetryable(t *testing.T) {
	cache, calls := ownerCache(t, nil, errors.New("RequestLimitExceeded"))

	cache.LearnVpcOwner(context.Background())
	assert.Equal(t, "", cache.VpcOwnerID())
	assert.Equal(t, 1, *calls)

	cache.LearnVpcOwner(context.Background())
	assert.Equal(t, 2, *calls, "the next call tries again")
}

// learn runs one GetVpcSubnets, which is what fills the owner.
func learn(cache *EC2InstanceMetadataCache) error {
	_, err := cache.GetVpcSubnets(context.Background())
	return err
}
