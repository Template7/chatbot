package backend

import (
	"encoding/json"
	"time"
)

// Time is a backend timestamp: unix milliseconds on the wire from the backend.
//
// It marshals as an RFC 3339 date in the process's local time zone (set TZ),
// such as "2026-12-04T11:27:21+08:00", because tool results go to the model as
// JSON and models misread raw epoch numbers (one turned 1796354841194 into a
// date in 2066). Zero is "no time" and is dropped by omitempty.
type Time int64

// MarshalJSON writes the time as an RFC 3339 string.
func (t Time) MarshalJSON() ([]byte, error) {
	if t == 0 {
		return []byte(`""`), nil
	}
	return json.Marshal(time.UnixMilli(int64(t)).Local().Format(time.RFC3339))
}

// UnmarshalJSON reads unix milliseconds, as the backend sends them, or the
// RFC 3339 string MarshalJSON writes ("" is zero).
func (t *Time) UnmarshalJSON(b []byte) error {
	var ms int64
	if err := json.Unmarshal(b, &ms); err == nil {
		*t = Time(ms)
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if s == "" {
		*t = 0
		return nil
	}
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return err
	}
	*t = Time(v.UnixMilli())
	return nil
}
