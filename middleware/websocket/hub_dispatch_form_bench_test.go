package websocket

import (
	"fmt"
	"testing"
)

// BenchmarkHubDispatchForm compares the two write forms of Hub.dispatch on
// the same Conns, whatever hubWorkersMin is. -count repeats each form back
// to back, so on a machine with other load run it one form at a time and
// alternate the forms round by round, in the opposite order every other
// round:
//
//	go test -c -o f.test ./middleware/websocket
//	./f.test -test.run '^$' -test.bench 'HubDispatchForm/.*/perconn$' -test.benchtime 100ms
//	./f.test -test.run '^$' -test.bench 'HubDispatchForm/.*/workers$' -test.benchtime 100ms
func BenchmarkHubDispatchForm(b *testing.B) {
	pm, err := NewPreparedMessage(OpBinary, make([]byte, 128))
	if err != nil {
		b.Fatal(err)
	}
	for _, n := range []int{8, 32, 128, 256, 512, 1024} {
		b.Run(fmt.Sprintf("conns=%d", n), func(b *testing.B) {
			conns := loopbackConns(b, n)
			maxConc := DefaultHubConcurrency()
			h := NewHub(HubConfig{})
			for _, form := range []struct {
				name string
				run  func(d *hubDispatch) (int, error)
			}{
				{"perconn", func(d *hubDispatch) (int, error) { return d.perConn(conns, nil, maxConc) }},
				{"workers", func(d *hubDispatch) (int, error) { return d.workers(conns, maxConc) }},
			} {
				b.Run(form.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						got, err := form.run(&hubDispatch{h: h, pm: pm})
						if err != nil || got != n {
							b.Fatalf("delivered %d of %d, err %v", got, n, err)
						}
					}
				})
			}
		})
	}
}
