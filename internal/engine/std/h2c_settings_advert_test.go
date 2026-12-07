package std

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/resource"

	"golang.org/x/net/http2"
)

// advertisedSettings dials addr as an HTTP/2 prior-knowledge client and returns
// the settings of the first non-ACK SETTINGS frame the server sends.
func advertisedSettings(t *testing.T, addr string) map[http2.SettingID]uint32 {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, http2.ClientPreface); err != nil {
		t.Fatalf("write preface: %v", err)
	}
	fr := http2.NewFramer(c, c)
	if err := fr.WriteSettings(); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("read the server's SETTINGS: %v", err)
		}
		sf, ok := f.(*http2.SettingsFrame)
		if !ok || sf.IsAck() {
			continue
		}
		got := map[http2.SettingID]uint32{}
		_ = sf.ForeachSetting(func(s http2.Setting) error {
			got[s.ID] = s.Val
			return nil
		})
		return got
	}
}

// TestH2CAdvertisedFrameSizeAndWindow reads the SETTINGS frame a std server
// sends and checks the two values Config.MaxFrameSize and
// Config.InitialWindowSize decide. A zero Config advertises 1 MiB for both, as
// x/net's server does by default; a set value is advertised as it is set, except that std raises
// a window below 65535 to 65535.
func TestH2CAdvertisedFrameSizeAndWindow(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name          string
		frame, window uint32 // Config values, 0 = unset
		wantFrame     uint32
		wantWindow    uint32
	}{
		{"zero Config", 0, 0, mib, mib},
		{"set", 32 << 10, 256 << 10, 32 << 10, 256 << 10},
		// Below the protocol default the std engine raises the window to it
		// (see TestH2CSmallWindowUpload); from it up the value is advertised as set.
		{"window 16 KiB is raised", 0, 16 << 10, mib, 65535},
		{"window 65534 is raised", 0, 65534, mib, 65535},
		{"window 65535 is kept", 0, 65535, mib, 65535},
		{"window 65536 is kept", 0, 65536, mib, 65536},
		{"largest window", 0, 1<<31 - 1, mib, 1<<31 - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, addr := startH2CEngineWith(t, newPathHandler(), nil, func(c *resource.Config) {
				c.MaxFrameSize = tc.frame
				c.InitialWindowSize = tc.window
			})
			got := advertisedSettings(t, addr)
			if v, ok := got[http2.SettingMaxFrameSize]; !ok || v != tc.wantFrame {
				t.Errorf("SETTINGS_MAX_FRAME_SIZE = %d (sent: %v), want %d", v, ok, tc.wantFrame)
			}
			if v, ok := got[http2.SettingInitialWindowSize]; !ok || v != tc.wantWindow {
				t.Errorf("SETTINGS_INITIAL_WINDOW_SIZE = %d (sent: %v), want %d", v, ok, tc.wantWindow)
			}
		})
	}
}
