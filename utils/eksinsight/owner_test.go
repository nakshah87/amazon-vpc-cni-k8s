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

package eksinsight

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ownerless returns a registry that does not know the owning account, which is how one starts
// before ipamd has reached EC2.
func ownerless() (*Registry, *fakeClock) {
	clk := &fakeClock{t: time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)}
	return NewRegistry(DefaultMaxSubnets, testRefusalGap, clk.now), clk
}

// owners returns the owning account on every series a scrape would see.
func owners(t *testing.T, r *Registry) []string {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(r))
	families, err := reg.Gather()
	require.NoError(t, err)

	var accounts []string
	for _, family := range families {
		if family.GetName() != MetricName {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == labelSubnetOwner {
					accounts = append(accounts, label.GetValue())
				}
			}
		}
	}
	return accounts
}

// ---------- the gate ----------

func TestNothingPublishesWhileTheOwningAccountIsUnknown(t *testing.T) {
	r, clk := ownerless()
	keepFailing(r, clk, holdDown, subnetA)
	warn(r, subnetB)
	keepRefusing(r, clk, WarningHoldDown, subnetB)

	assert.Empty(t, published(t, r), "the account is part of the series, so there is no series")
	assert.Equal(t, 0, series(r))
}

func TestWhatTheOwnerGateWithholdsIsCounted(t *testing.T) {
	r, clk := ownerless()
	keepFailing(r, clk, holdDown, subnetA)

	assert.Equal(t, 1.0, dropped(t, r, dropReasonUnknownOwner))
	assert.Zero(t, dropped(t, r, dropReasonCap), "the cap withheld nothing; the owner did")
}

// Only what would have published is counted. A subnet still inside its hold-down is not being
// withheld for want of an owner.
func TestASubnetInsideItsHoldDownIsNotCountedAsOwnerless(t *testing.T) {
	r, _ := ownerless()
	record(r, subnetA)

	assert.Zero(t, dropped(t, r, dropReasonUnknownOwner))
}

// A late owner heals the series rather than losing it: the subnets held back publish on the
// next scrape, which is what makes a throttled DescribeSubnets at startup survivable.
func TestLearningTheOwnerLatePublishesWhatWasHeldBack(t *testing.T) {
	r, clk := ownerless()
	keepFailing(r, clk, holdDown, subnetA)
	require.Empty(t, published(t, r))

	r.SetVpcOwner(testAccount)

	assert.Equal(t, []string{subnetA}, failures(t, r))
	assert.Equal(t, []string{testAccount}, owners(t, r))
	assert.Zero(t, dropped(t, r, dropReasonUnknownOwner))
}

// The owner is withheld before the cap is applied, so an ownerless subnet never occupies a cap
// slot it cannot publish into.
func TestTheOwnerGateDoesNotConsumeCapSlots(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)}
	r := NewRegistry(1, testRefusalGap, clk.now)
	keepFailing(r, clk, holdDown, subnetA, subnetB)

	assert.Zero(t, dropped(t, r, dropReasonCap))
	assert.Equal(t, 2.0, dropped(t, r, dropReasonUnknownOwner), "both, not just the one over the cap")
}

// ---------- the label ----------

func TestBothKindsCarryTheOwningAccount(t *testing.T) {
	r, clk := newTestRegistry()
	for elapsed := time.Duration(0); elapsed <= holdDown; elapsed += 10 * time.Second {
		record(r, subnetA)
		warn(r, subnetB)
		clk.advance(10 * time.Second)
	}

	require.Equal(t, []string{subnetA}, failures(t, r))
	require.Equal(t, []string{subnetB}, warnings(t, r))
	assert.Equal(t, []string{testAccount, testAccount}, owners(t, r))
}

// Every subnet on a node is in one VPC and so has one owner, which keeps the label from
// splitting one node's report across accounts.
func TestEverySubnetReportsTheSameOwner(t *testing.T) {
	r, clk := newTestRegistry()
	keepFailing(r, clk, holdDown, subnetA, subnetB, subnetC)

	require.Len(t, failures(t, r), 3)
	assert.Equal(t, []string{testAccount, testAccount, testAccount}, owners(t, r))
}

func TestTheOwnerLabelNameIsTheDocumentedOne(t *testing.T) {
	assert.Equal(t, "resource_subnet_owner_id", labelSubnetOwner)
}

// ---------- SetVpcOwner and NeedsVpcOwner ----------

func TestSetVpcOwnerIgnoresAnEmptyAccount(t *testing.T) {
	r, clk := ownerless()
	keepFailing(r, clk, holdDown, subnetA)

	r.SetVpcOwner("")
	assert.Empty(t, published(t, r), "an empty account is not an account")
}

func TestNeedsVpcOwnerOnlyWhenSomethingIsRecorded(t *testing.T) {
	r, _ := ownerless()
	assert.False(t, r.NeedsVpcOwner(), "nothing is recorded, so nothing needs an owner")

	record(r, subnetA)
	assert.True(t, r.NeedsVpcOwner())

	r.SetVpcOwner(testAccount)
	assert.False(t, r.NeedsVpcOwner(), "the owner is known, so EC2 is not asked again")
}

// A warning on its own is enough: the owner has to be fetched whichever kind recorded first.
func TestNeedsVpcOwnerForAWarningAlone(t *testing.T) {
	r, _ := ownerless()
	warn(r, subnetA)
	assert.True(t, r.NeedsVpcOwner())
}

func TestANilRegistryIsANoOpForTheOwner(t *testing.T) {
	var r *Registry
	assert.NotPanics(t, func() {
		r.SetVpcOwner(testAccount)
		assert.False(t, r.NeedsVpcOwner())
	})
}
