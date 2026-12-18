package corpactions

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEventExDateFormats(t *testing.T) {
	var evs []Event
	require.NoError(t, json.Unmarshal([]byte(`[
		{"ticker":"AAPL","type":"split","ex_date":"2026-12-11","ratio":2},
		{"ticker":"NVDA","type":"approval","ex_date":"2026-12-11T14:30:00Z","ratio":0.5}]`), &evs))
	require.Equal(t, time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), evs[0].ExDate)
	require.Equal(t, 2.0, evs[0].Ratio)
	require.Equal(t, Approval, evs[1].Type)
	require.Equal(t, time.Date(2026, 12, 11, 14, 30, 0, 0, time.UTC), evs[1].ExDate.UTC())
	require.Error(t, json.Unmarshal([]byte(`[{"ticker":"X","type":"split","ex_date":"12/11/2026"}]`), &evs))
}
