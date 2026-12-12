//go:build testing

package megamind

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOmniDeviceRateBucketsAtCapacity(t *testing.T) {
	d := newOmniDevices()
	now := time.Now()
	allow := func(b *omniRateBucket, key string) bool {
		return b.allow(now, []string{key}, []int{2})
	}
	require.True(t, allow(&d.authenticated, "trusted"))
	for i := range omniRateCapacity {
		require.True(t, allow(&d.public, strconv.Itoa(i)))
	}
	require.True(t, allow(&d.public, "0"))
	require.False(t, d.public.allow(now, []string{"0", "new"}, []int{2, 2}))
	require.True(t, d.public.allow(now, []string{"0", "new"}, []int{3, 2}))
	require.Len(t, d.public.windows, omniRateCapacity)
	require.NotContains(t, d.public.windows, "1")
	require.False(t, allow(&d.public, "0"))
	require.True(t, allow(&d.authenticated, "trusted"))
	require.False(t, allow(&d.authenticated, "trusted"))

	now = now.Add(time.Minute)
	require.True(t, allow(&d.public, "0"))
	require.Len(t, d.public.windows, 1)
	require.True(t, allow(&d.authenticated, "trusted"))
}
