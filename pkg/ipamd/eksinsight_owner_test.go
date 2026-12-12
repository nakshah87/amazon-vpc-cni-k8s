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

package ipamd

import (
	"context"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws/amazon-vpc-cni-k8s/utils/eksinsight"
)

// ownerlessCtx returns a context whose registry does not know the owning account yet, which is
// how ipamd starts before it has reached EC2.
func ownerlessCtx(t *testing.T, m *testMocks) (*IPAMContext, *testClock) {
	t.Helper()
	ctx := ctxWith(m, dsWith(t, 0, subnetA, 0))
	clk := &testClock{t: time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)}
	ctx.eksInsights = eksinsight.NewRegistry(20, clk.now)
	ctx.eksRefusals = eksinsight.NewRefusals(clk.now)
	return ctx, clk
}

// keepRefusingCard records a refusal every 10s for d, so the warning's hold-down is served.
func keepRefusingCard(ctx *IPAMContext, clk *testClock, d time.Duration, subnet string) {
	for elapsed := time.Duration(0); elapsed <= d; elapsed += 10 * time.Second {
		ctx.eksInsights.RecordCapacityLow([]string{subnet}, eksinsight.WarningHoldDown)
		clk.advance(10 * time.Second)
	}
}

func TestEc2IsNotAskedForTheOwnerWhileNothingIsRecorded(t *testing.T) {
	m := setup(t)
	defer m.ctrl.Finish()

	ctx, _ := ownerlessCtx(t, m)
	// Neither call is expected: a healthy node must not pay a DescribeSubnets for a metric it
	// is not reporting.
	ctx.refreshVpcOwner(context.Background())
}

func TestARecordedSubnetMakesIpamdFetchTheOwner(t *testing.T) {
	m := setup(t)
	defer m.ctrl.Finish()

	ctx, clk := ownerlessCtx(t, m)
	keepRefusingCard(ctx, clk, eksinsight.WarningHoldDown, subnetA)
	require.True(t, ctx.eksInsights.NeedsVpcOwner())

	m.awsutils.EXPECT().LearnVpcOwner(gomock.Any()).Times(1)
	m.awsutils.EXPECT().VpcOwnerID().Return(testAccount).Times(1)

	ctx.refreshVpcOwner(context.Background())
	assert.False(t, ctx.eksInsights.NeedsVpcOwner(), "the owner is now known")
}

func TestTheOwnerIsFetchedOnlyUntilItIsKnown(t *testing.T) {
	m := setup(t)
	defer m.ctrl.Finish()

	ctx, clk := ownerlessCtx(t, m)
	keepRefusingCard(ctx, clk, eksinsight.WarningHoldDown, subnetA)

	m.awsutils.EXPECT().LearnVpcOwner(gomock.Any()).Times(1)
	m.awsutils.EXPECT().VpcOwnerID().Return(testAccount).Times(1)

	for i := 0; i < 5; i++ {
		ctx.refreshVpcOwner(context.Background())
	}
}

// A multi-network-card node reports one account for every card. The card keys which subnets are
// blamed, not what the series says about them, and a node's cards are all in one VPC.
func TestEveryNetworkCardReportsTheSameOwner(t *testing.T) {
	m := setup(t)
	defer m.ctrl.Finish()

	ctx := ctxWith(m, dsWith(t, 0, subnetA, 0), dsWith(t, 1, subnetB, 0))
	clk := withInsights(ctx)
	refuseCard(ctx, 0, subnetA)
	refuseCard(ctx, 1, subnetB)
	s := &server{ipamContext: ctx}

	keepFailing(s, clk, 0, 1)

	require.Equal(t, []string{subnetA, subnetB}, published(t, ctx))
	assert.Equal(t, []string{testAccount, testAccount}, publishedOwners(t, ctx),
		"both cards' subnets name the account, and the same one")
}

// publishedOwners returns the owning account on every series a scrape would see.
func publishedOwners(t *testing.T, ctx *IPAMContext) []string {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(ctx.eksInsights))
	families, err := reg.Gather()
	require.NoError(t, err)

	var accounts []string
	for _, family := range families {
		if family.GetName() != eksinsight.MetricName {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "resource_subnet_owner_id" {
					accounts = append(accounts, label.GetValue())
				}
			}
		}
	}
	return accounts
}

// A failed fetch leaves the owner unknown, so the next tick asks again rather than giving up on
// the node for good.
func TestAFailedFetchIsRetriedOnTheNextTick(t *testing.T) {
	m := setup(t)
	defer m.ctrl.Finish()

	ctx, clk := ownerlessCtx(t, m)
	keepRefusingCard(ctx, clk, eksinsight.WarningHoldDown, subnetA)

	m.awsutils.EXPECT().LearnVpcOwner(gomock.Any()).Times(3)
	m.awsutils.EXPECT().VpcOwnerID().Return("").Times(3)

	for i := 0; i < 3; i++ {
		ctx.refreshVpcOwner(context.Background())
		assert.True(t, ctx.eksInsights.NeedsVpcOwner(), "still unknown, so still asking")
	}
}
