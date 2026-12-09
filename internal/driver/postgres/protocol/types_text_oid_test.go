package protocol

import "testing"

func TestDecodeOidBinary(t *testing.T) {
	for _, c := range []struct {
		src  []byte
		want int64
	}{
		{[]byte{0, 0, 0, 0}, 0},
		{[]byte{0, 0, 0, 26}, 26},
		{[]byte{0, 0, 0x40, 0}, 16384},
		{[]byte{0x7f, 0xff, 0xff, 0xff}, 2147483647},
		{[]byte{0x80, 0, 0, 0}, 2147483648},
		{[]byte{0xff, 0xff, 0xff, 0xff}, 4294967295},
	} {
		v, err := LookupOID(OIDOid).DecodeBinary(c.src)
		if err != nil || v != c.want {
			t.Errorf("% x: got %v err %v, want %d", c.src, v, err, c.want)
		}
	}
	if _, err := decodeOidBinary([]byte{0, 0, 1}); err == nil {
		t.Error("a 3-byte oid must be an error")
	}
}

// The text decoder of oid gives the int64 the binary decoder gives, over the
// whole unsigned range, and an error (never a zero) for what is not an oid.
func TestDecodeOidText(t *testing.T) {
	dec := LookupOID(OIDOid).DecodeText
	if dec == nil {
		t.Fatal("oid has no text decoder")
	}
	for _, c := range []struct {
		src  string
		want int64
	}{
		{"0", 0},
		{"26", 26},
		{"2147483647", 2147483647},
		{"2147483648", 2147483648},
		{"4294967295", 4294967295},
	} {
		v, err := dec([]byte(c.src))
		if err != nil || v != c.want {
			t.Errorf("%q: got %#v err %v, want int64(%d)", c.src, v, err, c.want)
		}
	}
	for _, bad := range []string{"-1", "4294967296", "x", "", "+1", " 1", "1 ", "99999999999", "18446744073709551616"} {
		if v, err := dec([]byte(bad)); err == nil {
			t.Errorf("%q: got %#v, want an error", bad, v)
		} else if v != nil {
			t.Errorf("%q: got the value %#v beside the error %v, want nil", bad, v, err)
		}
	}
}

// Each of the eight binary-to-text types has a text decoder that gives the Go
// type and value of its binary decoder for the same value (the server's text
// under the default settings).
func TestBinaryTextCodecsTextPathMatchesBinary(t *testing.T) {
	for _, c := range []struct {
		oid  uint32
		wire []byte
		text string
	}{
		{OIDOid, []byte{0xff, 0xff, 0xff, 0xff}, "4294967295"},
		{OIDOid, []byte{0, 0, 0, 0}, "0"},
		{OIDTime, []byte{0, 0, 0, 0x0a, 0x8b, 0xe6, 0x26, 0x08}, "12:34:56.789"},
		{OIDTimetz, []byte{0, 0, 0, 0x0a, 0x8b, 0xe6, 0x26, 0x08, 0xff, 0xff, 0xb2, 0xa8}, "12:34:56.789+05:30"},
		// 1 year 2 mons -3 days +04:05:06.789, the IntervalStyle postgres (default) text.
		{OIDInterval, []byte{0, 0, 0, 0x03, 0x6c, 0x97, 0xca, 0x88, 0xff, 0xff, 0xff, 0xfd, 0, 0, 0, 0x0e}, "1 year 2 mons -3 days +04:05:06.789"},
		{OIDInterval, []byte{0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}, "-1 days"},
		{OIDInet, []byte{2, 24, 0, 4, 192, 168, 1, 5}, "192.168.1.5/24"},
		{OIDInet, []byte{3, 128, 0, 16, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}, "::1"},
		{OIDCidr, []byte{2, 8, 1, 4, 10, 0, 0, 0}, "10.0.0.0/8"},
		{OIDMacaddr, []byte{8, 0, 0x2b, 1, 2, 3}, "08:00:2b:01:02:03"},
		{OIDMacaddr8, []byte{8, 0, 0x2b, 1, 2, 3, 4, 5}, "08:00:2b:01:02:03:04:05"},
	} {
		codec := LookupOID(c.oid)
		if codec == nil || codec.DecodeText == nil || codec.DecodeBinary == nil {
			t.Fatalf("oid %d: both decoders must be registered", c.oid)
		}
		bv, err := codec.DecodeBinary(c.wire)
		if err != nil {
			t.Fatalf("oid %d binary: %v", c.oid, err)
		}
		tv, err := codec.DecodeText([]byte(c.text))
		if err != nil {
			t.Fatalf("oid %d text %q: %v", c.oid, c.text, err)
		}
		if bv != tv {
			t.Errorf("oid %d: binary gives %#v, text gives %#v; want the same type and value", c.oid, bv, tv)
		}
	}
}
