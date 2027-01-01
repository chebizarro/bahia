package localstore

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOutboxDeliveryLockSharesOwnershipAndHonorsWaitCancellation(t *testing.T) {
	first, path := openTempOutbox(t)
	second, err := OpenOutbox(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, second.Close()) }()
	id := outboxEvent(t, "shared-ownership").ID
	release, acquired := first.TryDelivery(id)
	require.True(t, acquired)
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	otherRelease, err := second.LockDelivery(ctx, id)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, otherRelease)
	release()
	otherRelease, err = second.LockDelivery(t.Context(), id)
	require.NoError(t, err)
	defer otherRelease()
	_, acquired = first.TryDelivery(id)
	require.False(t, acquired)
	release() // A completed old owner cannot clear a later owner's guard.
	_, acquired = first.TryDelivery(id)
	require.False(t, acquired)
	otherRelease()
	finalRelease, acquired := first.TryDelivery(id)
	require.True(t, acquired)
	finalRelease()
}
