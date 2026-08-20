package eventbus

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDataKeyTrackerRecordsMapPayloadKeys(t *testing.T) {
	bus := New()
	defer bus.Close()
	tracker := NewDataKeyTracker()
	bus.Use(tracker)

	require.NoError(t, bus.Subscribe("order.created", func(string, any) {}))
	require.NoError(t, bus.PublishSync("order/created", map[string]any{
		"id":     "A-1",
		"amount": 100,
	}))
	require.NoError(t, bus.PublishSync("order.created", map[string]string{
		"status": "paid",
	}))

	assert.Equal(t, []string{"amount", "id", "status"}, tracker.ListDataKeys("order.created"))
	assert.Equal(t, map[string][]string{
		"order.created": {"amount", "id", "status"},
	}, tracker.Snapshot())
}

func TestDataKeyTrackerIgnoresNonMapPayloadAndCanReset(t *testing.T) {
	bus := New()
	defer bus.Close()
	tracker := NewDataKeyTracker()
	bus.Use(tracker)

	require.NoError(t, bus.Subscribe("plain.topic", func(string, any) {}))
	require.NoError(t, bus.PublishSync("plain.topic", "payload"))
	assert.Empty(t, tracker.ListDataKeys("plain.topic"))

	require.NoError(t, bus.PublishSync("plain.topic", map[string]int{"n": 1}))
	assert.Equal(t, []string{"n"}, tracker.ListDataKeys("plain.topic"))

	tracker.Reset()
	assert.Empty(t, tracker.ListDataKeys("plain.topic"))
}

func TestDataKeyTrackerHonorsLimits(t *testing.T) {
	bus := New()
	defer bus.Close()
	tracker := NewDataKeyTracker(WithDataKeyTrackerLimits(1, 2))
	bus.Use(tracker)

	require.NoError(t, bus.Subscribe("limited.one", func(string, any) {}))
	require.NoError(t, bus.Subscribe("limited.two", func(string, any) {}))
	require.NoError(t, bus.PublishSync("limited.one", map[string]any{
		"a": 1,
		"b": 2,
		"c": 3,
	}))
	require.NoError(t, bus.PublishSync("limited.two", map[string]any{"x": 1}))

	assert.Len(t, tracker.ListDataKeys("limited.one"), 2)
	assert.Empty(t, tracker.ListDataKeys("limited.two"))
}

func TestDataKeyTrackerConcurrentPublish(t *testing.T) {
	bus := New(-1)
	defer bus.Close()
	tracker := NewDataKeyTracker()
	bus.Use(tracker)

	require.NoError(t, bus.Subscribe("concurrent.keys", func(string, any) {}))

	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			key := string(rune('a' + i%4))
			require.NoError(t, bus.PublishSync("concurrent.keys", map[string]any{key: i}))
		})
	}
	wg.Wait()

	assert.Equal(t, []string{"a", "b", "c", "d"}, tracker.ListDataKeys("concurrent.keys"))
}
