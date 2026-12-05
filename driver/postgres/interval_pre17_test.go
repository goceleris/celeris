package postgres

import (
	"math"
	"testing"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

func intervalWire(us int64, day, mon int32) []byte {
	b := make([]byte, 16)
	for i := 0; i < 8; i++ {
		b[i] = byte(uint64(us) >> (56 - 8*i))
	}
	for i := 0; i < 4; i++ {
		b[8+i] = byte(uint32(day) >> (24 - 8*i))
		b[12+i] = byte(uint32(mon) >> (24 - 8*i))
	}
	return b
}

// The interval whose three fields are all at their largest value is infinity on
// PostgreSQL 17 and later and a finite interval on older servers. The conn learns
// the server's version from ParameterStatus once, and the codecs of its results
// follow it: a result on a pre-17 conn reads the finite text, on a 17 conn
// infinity, whatever the column's other cells are.
func TestIntervalExtremeFollowsServerVersion(t *testing.T) {
	maxWire := intervalWire(math.MaxInt64, math.MaxInt32, math.MaxInt32)
	minWire := intervalWire(math.MinInt64, math.MinInt32, math.MinInt32)
	oneDay := intervalWire(0, 1, 0)
	const finiteMax = "178956970 years 7 mons 2147483647 days 2562047788:00:54.775807"
	for _, c := range []struct {
		version string
		want    [3]string
	}{
		{"14.22 (Debian 14.22-1.pgdg13+1)", [3]string{finiteMax, "-178956970 years -8 mons -2147483648 days -2562047788:00:54.775808", "1 day"}},
		{"16.13", [3]string{finiteMax, "-178956970 years -8 mons -2147483648 days -2562047788:00:54.775808", "1 day"}},
		{"17.9", [3]string{"infinity", "-infinity", "1 day"}},
		{"18.3 (Debian 18.3-1.pgdg13+1)", [3]string{"infinity", "-infinity", "1 day"}},
		{"", [3]string{"infinity", "-infinity", "1 day"}},
		{"unknown", [3]string{"infinity", "-infinity", "1 day"}},
	} {
		conn := &pgConn{}
		if c.version != "" {
			payload := append(append([]byte("server_version\x00"), c.version...), 0)
			if err := conn.dispatch(protocol.BackendParameterStatus, payload); err != nil {
				t.Fatal(err)
			}
		}
		cols := []protocol.ColumnDesc{{Name: "i", TypeOID: protocol.OIDInterval, FormatCode: protocol.FormatBinary}}
		req := &pgRequest{conn: conn}
		rows := acquireRows(acquirePGRows(cols, [][][]byte{{maxWire}, {minWire}, {oneDay}}, false, req, nil), nil, nil)
		for i := 0; rows.Next(); i++ {
			var s string
			if err := rows.Scan(&s); err != nil || s != c.want[i] {
				t.Errorf("server %q row %d: %q err %v, want %q", c.version, i, s, err, c.want[i])
			}
		}
	}
}

func TestNoteServerVersion(t *testing.T) {
	for v, want := range map[string]bool{"9.6.24": true, "14.22": true, "16.13 (Debian)": true, "17.0": false, "17beta1": false, "18.3": false, "x": false} {
		c := &pgConn{}
		c.noteServerVersion(v)
		c.noteServerVersion("") // an empty report does not undo what was learned
		if v != "" && c.pre17.Load() != want {
			t.Errorf("server_version %q: pre17 = %v, want %v", v, !want, want)
		}
	}
}
