//go:build linux

package iouring

import (
	"bufio"
	"net"
	"testing"
	"time"
)

// celeris#886 item 9. One rule for OnError on both engines: it is called
// whenever one is registered, with detachMu held if the conn has one and
// otherwise inline on the worker. A sync conn with no detachMu is one whose
// handler registers a callback (Context.SetWSErrorHandler, exported) and does
// not Detach, or whose Detach faulted and was rolled back (the rollback puts
// detachMu back to nil and leaves the callback). epoll's side is pinned by
// TestEpollRecvPathOnErrorSync908 and TestEpollAdoptCarriedOnErrorSync908;
// these are the io_uring side.

func TestIouringRecvPathOnErrorSyncNoDetachMuIsDelivered886(t *testing.T) {
	e, h := start908(t, false, false)
	client, err := net.DialTimeout("tcp", e.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.Write([]byte("GET /onerr HTTP/1.1\r\nHost: x\r\n\r\n" + carryBad908)); err != nil {
		t.Fatalf("write: %v", err)
	}
	br := bufio.NewReader(client)
	for i, want := range []int{200, 400} {
		code, _, err := readBody543(client, br, 3*time.Second)
		if err != nil || code != want {
			t.Fatalf("response %d: got %d, err %v, want %d", i+1, code, err, want)
		}
	}
	// The engine calls OnError before it closes the conn, so once the close is
	// seen the callback has had its chance.
	if !hasEOF908(client, br, 3*time.Second) {
		t.Fatal("the conn stayed open after the 400")
	}
	select {
	case err := <-h.errs:
		if err == nil {
			t.Errorf("the error callback got a nil error")
		}
	case <-time.After(2 * time.Second):
		t.Errorf("the conn ended on a parse error and its OnError was never called: a sync conn with no detachMu gets it, as on epoll")
	}
}

func TestIouringAdoptCarriedOnErrorSyncNoDetachMuIsDelivered886(t *testing.T) {
	e, h := start908(t, false, false)
	runCarryReplies908(t, e.AdoptConn, "GET /onerr HTTP/1.1\r\nHost: x\r\n\r\n"+carryBad908, []step908{{200, "/onerr"}, {400, ""}})
	select {
	case err := <-h.errs:
		if err == nil {
			t.Errorf("the error callback got a nil error")
		}
	case <-time.After(2 * time.Second):
		t.Errorf("the replay ended on a parse error and its OnError was never called: a sync conn with no detachMu gets it, as on epoll")
	}
}
