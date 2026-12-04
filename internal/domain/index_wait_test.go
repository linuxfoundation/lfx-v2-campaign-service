// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package domain

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIndexWaitFromIsNilUnlessAttached(t *testing.T) {
	assert.Nil(t, IndexWaitFrom(context.Background()))

	ctx, w := WithIndexWait(context.Background())
	require.NotNil(t, w)
	assert.Same(t, w, IndexWaitFrom(ctx))
}

func TestIndexWaitKeepsQueueOrderAndCopiesOut(t *testing.T) {
	_, w := WithIndexWait(context.Background())
	w.Add(7)
	w.Add(3)
	ids := w.IDs()
	assert.Equal(t, []int64{7, 3}, ids)

	ids[0] = 99
	assert.Equal(t, []int64{7, 3}, w.IDs(), "callers must not be able to change the recorded ids")
}

func TestIndexWaitIsSafeForConcurrentAdds(t *testing.T) {
	_, w := WithIndexWait(context.Background())
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() { w.Add(int64(i)) })
	}
	wg.Wait()
	assert.Len(t, w.IDs(), 50)
}
