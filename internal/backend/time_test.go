package backend

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestTimeIsReadableForTheModel(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("TST", 8*3600)
	t.Cleanup(func() { time.Local = local })

	var e HistoryEntry
	if err := json.Unmarshal([]byte(`{"direction":"withdraw","timestamp":1796354841216}`), &e); err != nil {
		t.Fatal(err)
	}
	if e.Timestamp != 1796354841216 {
		t.Fatalf("timestamp = %d", e.Timestamp)
	}
	b, _ := json.Marshal(e)
	if want := `"timestamp":"2026-12-04T11:27:21+08:00"`; !strings.Contains(string(b), want) {
		t.Fatalf("got %s, want %s", b, want)
	}

	var back HistoryEntry
	if err := json.Unmarshal(b, &back); err != nil || back.Timestamp != 1796354841000 {
		t.Fatalf("round trip = %d, %v", back.Timestamp, err)
	}

	// an unset time stays out of omitempty fields
	b, _ = json.Marshal(WalletRequest{CreatedAt: 1796354841216})
	if strings.Contains(string(b), "reviewedAt") {
		t.Fatalf("zero reviewedAt was written: %s", b)
	}
}
