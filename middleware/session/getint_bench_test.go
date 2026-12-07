package session

import "testing"

// The typed getters on a number as it is after a save and load (float64) and
// as stored in the request (int).
func BenchmarkGetInt(b *testing.B) {
	s := &Session{data: map[string]any{"f": float64(7), "i": 7}}
	b.Run("float64", func(b *testing.B) {
		b.ReportAllocs()
		var n int
		for b.Loop() {
			n += s.GetInt("f")
		}
		_ = n
	})
	b.Run("int", func(b *testing.B) {
		b.ReportAllocs()
		var n int
		for b.Loop() {
			n += s.GetInt("i")
		}
		_ = n
	})
}
