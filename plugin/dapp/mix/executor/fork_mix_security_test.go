// Copyright Fuzamei Corp. 2018 All Rights Reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package executor

import (
	"math"
	"testing"

	mixTy "github.com/33cn/plugin/plugin/dapp/mix/types"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddDepositAmountFork(t *testing.T) {
	tests := []struct {
		name          string
		sum           uint64
		amount        uint64
		checkOverflow bool
		want          uint64
		wantErr       bool
	}{
		{name: "pre-fork keeps wrap behavior", sum: math.MaxUint64, amount: 2, checkOverflow: false, want: 1},
		{name: "post-fork accepts max int64", sum: 0, amount: math.MaxInt64, checkOverflow: true, want: math.MaxInt64},
		{name: "post-fork accepts exact boundary", sum: math.MaxInt64 - 1, amount: 1, checkOverflow: true, want: math.MaxInt64},
		{name: "post-fork rejects max int64 plus one", sum: math.MaxInt64, amount: 1, checkOverflow: true, wantErr: true},
		{name: "post-fork accepts zero at max", sum: math.MaxInt64, amount: 0, checkOverflow: true, want: math.MaxInt64},
		{name: "post-fork rejects uint64 max", sum: 0, amount: math.MaxUint64, checkOverflow: true, wantErr: true},
		{name: "post-fork rejects invalid prior sum", sum: math.MaxInt64 + 1, amount: 0, checkOverflow: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := addDepositAmount(tt.sum, tt.amount, tt.checkOverflow)
			if tt.wantErr {
				require.Error(t, err)
				assert.Equal(t, mixTy.ErrAmountOverflow, errors.Cause(err))
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestRecordNullifierFork(t *testing.T) {
	seen := make(map[string]struct{})
	require.NoError(t, recordNullifier(seen, "nullifier-1", false))
	require.NoError(t, recordNullifier(seen, "nullifier-1", false))
	assert.Empty(t, seen, "pre-fork must keep old behavior and not track duplicates")

	require.NoError(t, recordNullifier(seen, "nullifier-1", true))
	err := recordNullifier(seen, "nullifier-1", true)
	require.Error(t, err)
	assert.Equal(t, mixTy.ErrNulliferHashExist, errors.Cause(err))
	assert.Len(t, seen, 1)

	require.NoError(t, recordNullifier(seen, "nullifier-2", true))
	assert.Len(t, seen, 2)
}
