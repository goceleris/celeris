package sse

// The source check of endTail's barrier (celeris#1538, round 4).
//
// TestBrokerReplayTailPreparedEventIsNotReordered forces the race of a
// PublishPrepared with a tail overflow, but it runs a copy of
// publishPreparedStore's per-subscriber step (a hook in the product would cost
// the live path). This test ties that copy to the real functions: it parses
// broker.go with go/parser (no type information, no build tag, every platform)
// and fails when one of the three facts the barrier relies on no longer holds
// in the source:
//
//  1. publishPreparedStore reads catchingUp and sends to the queue inside one
//     b.mu.RLock span, with no unlock between the read and the send;
//  2. endTail, after reading that the subscriber went back to catching up,
//     takes b.mu exclusively (Lock, then Unlock) before it clears inTail and
//     before it discards the queue;
//  3. fanOut sets catchingUp back to true only in the queue-full branch of its
//     queue send, and nothing else in the package sets it true but the
//     registration of a replaying subscriber (replayStart).
//
// Whoever changes one of these functions so that a fact fails re-proves the
// barrier, and the regression test, for the new shape. The check is a tripwire
// that sends the next author to the regression test and the report, not a proof.
// Its stated limits: a lock or unlock made through a helper method between the
// read and the send is not seen; a barrier inside a closure that never runs is
// not seen.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// brokerFunc1538 returns the method of *Broker in broker.go with that name,
// and its receiver's name.
func brokerFunc1538(t *testing.T, name string) (*ast.FuncDecl, string, *token.FileSet) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "broker.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse broker.go: %v", err)
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv == nil || fd.Name.Name != name || len(fd.Recv.List) != 1 {
			continue
		}
		recv := "_"
		if len(fd.Recv.List[0].Names) == 1 {
			recv = fd.Recv.List[0].Names[0].Name
		}
		return fd, recv, fset
	}
	t.Fatalf("broker.go has no method %s", name)
	return nil, "", nil
}

// walk1538 calls fn for every node of root with the nodes that enclose it.
func walk1538(root ast.Node, fn func(n ast.Node, stack []ast.Node)) {
	var stack []ast.Node
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		fn(n, stack)
		stack = append(stack, n)
		return true
	})
}

// sel1538 reports whether e is <...>.names[0].names[1]..., the selector chain
// ending in names (the first element of names may be the receiver).
func sel1538(e ast.Expr, names ...string) bool {
	for i := len(names) - 1; i >= 0; i-- {
		if i == 0 {
			id, ok := e.(*ast.Ident)
			if ok {
				return id.Name == names[0]
			}
		}
		s, ok := e.(*ast.SelectorExpr)
		if !ok || s.Sel.Name != names[i] {
			return false
		}
		e = s.X
	}
	return true
}

// call1538 reports whether n is a call of <...>.field.method with the given
// argument (an identifier such as true or false; "" for none).
func call1538(n ast.Node, field, method, arg string) bool {
	c, ok := n.(*ast.CallExpr)
	if !ok {
		return false
	}
	s, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || s.Sel.Name != method {
		return false
	}
	x, ok := s.X.(*ast.SelectorExpr)
	if !ok || x.Sel.Name != field {
		return false
	}
	if arg == "" {
		return len(c.Args) == 0
	}
	if len(c.Args) != 1 {
		return false
	}
	id, ok := c.Args[0].(*ast.Ident)
	return ok && id.Name == arg
}

// muCall1538 reports whether n is recv.mu.<method>(), not deferred.
func muCall1538(n ast.Node, stack []ast.Node, recv, method string) bool {
	c, ok := n.(*ast.CallExpr)
	if !ok || !sel1538(c.Fun, recv, "mu", method) {
		return false
	}
	return !slices.ContainsFunc(stack, func(s ast.Node) bool { _, d := s.(*ast.DeferStmt); return d })
}

func queueChan1538(e ast.Expr) bool {
	s, ok := e.(*ast.SelectorExpr)
	return ok && s.Sel.Name == "queue"
}

const barrierRegression1538 = "TestBrokerReplayTailPreparedEventIsNotReordered"

func TestBrokerReplayTailBarrierSource1538(t *testing.T) {
	t.Run("publishPreparedStore", func(t *testing.T) {
		fd, recv, _ := brokerFunc1538(t, "publishPreparedStore")
		var rlocks, runlocks, reads, sends []token.Pos
		walk1538(fd.Body, func(n ast.Node, stack []ast.Node) {
			switch {
			case muCall1538(n, stack, recv, "RLock"), muCall1538(n, stack, recv, "Lock"):
				rlocks = append(rlocks, n.Pos())
			case muCall1538(n, stack, recv, "RUnlock"), muCall1538(n, stack, recv, "Unlock"):
				runlocks = append(runlocks, n.Pos())
			case call1538(n, "catchingUp", "Load", ""):
				reads = append(reads, n.Pos())
			}
			if s, ok := n.(*ast.SendStmt); ok && queueChan1538(s.Chan) {
				sends = append(sends, s.Pos())
			}
		})
		if len(reads) == 0 || len(sends) == 0 {
			t.Fatalf("publishPreparedStore: %d reads of catchingUp, %d queue sends: the barrier in endTail relies on a PublishPrepared reading catchingUp and sending under b.mu shared; re-prove it and %s", len(reads), len(sends), barrierRegression1538)
		}
		for _, r := range reads {
			for _, s := range sends {
				if s < r {
					continue
				}
				// The span starts at the nearest lock event before the read, which
				// must be a lock, and runs to the send with no lock event between.
				lastLock, lastUnlock := token.NoPos, token.NoPos
				for _, l := range rlocks {
					if l < r && l > lastLock {
						lastLock = l
					}
				}
				for _, u := range runlocks {
					if u < r && u > lastUnlock {
						lastUnlock = u
					}
				}
				held := lastLock.IsValid() && lastLock > lastUnlock
				inSpan := func(p token.Pos) bool { return p > r && p < s }
				between := slices.ContainsFunc(runlocks, inSpan) || slices.ContainsFunc(rlocks, inSpan)
				if !held || between {
					t.Errorf("publishPreparedStore no longer holds %s.mu.RLock from its read of catchingUp to its queue send (the nearest lock event before the read is a lock: %v, a lock event between the read and the send: %v): endTail's barrier (%s.mu.Lock) waits out a PublishPrepared only while it holds the read lock across both, so re-prove the barrier and %s", recv, held, between, recv, barrierRegression1538)
				}
			}
		}
	})

	t.Run("endTail", func(t *testing.T) {
		fd, recv, fset := brokerFunc1538(t, "endTail")
		back, backAt := "", token.NoPos
		walk1538(fd.Body, func(n ast.Node, _ []ast.Node) {
			if a, ok := n.(*ast.AssignStmt); ok && len(a.Lhs) == 1 && len(a.Rhs) == 1 && call1538(a.Rhs[0], "catchingUp", "Load", "") {
				if id, ok := a.Lhs[0].(*ast.Ident); ok && back == "" {
					back, backAt = id.Name, a.Pos()
				}
			}
		})
		if back == "" {
			t.Fatalf("endTail no longer reads catchingUp into a variable: the barrier (%s.mu.Lock, then Unlock) must follow the read that the subscriber went back to catching up; re-prove it and %s", recv, barrierRegression1538)
		}
		// notBack reports whether stack is inside an if whose condition is !back
		// (the path of a subscriber that did not go back).
		notBack := func(stack []ast.Node) bool {
			return slices.ContainsFunc(stack, func(s ast.Node) bool {
				is, ok := s.(*ast.IfStmt)
				if !ok {
					return false
				}
				u, ok := is.Cond.(*ast.UnaryExpr)
				if !ok || u.Op != token.NOT {
					return false
				}
				id, ok := u.X.(*ast.Ident)
				return ok && id.Name == back
			})
		}
		lockAt, unlockAt := token.NoPos, token.NoPos
		var clears, discards []token.Pos
		walk1538(fd.Body, func(n ast.Node, stack []ast.Node) {
			switch {
			case muCall1538(n, stack, recv, "Lock") && !notBack(stack) && n.Pos() > backAt && lockAt == token.NoPos:
				lockAt = n.Pos() // on the went-back side only
			case muCall1538(n, stack, recv, "Unlock") && !notBack(stack) && lockAt != token.NoPos && unlockAt == token.NoPos:
				unlockAt = n.Pos()
			case call1538(n, "inTail", "Store", "false") && !notBack(stack):
				clears = append(clears, n.Pos())
			}
			if u, ok := n.(*ast.UnaryExpr); ok && u.Op == token.ARROW && queueChan1538(u.X) && !notBack(stack) {
				discards = append(discards, u.Pos())
			}
		})
		ok := lockAt.IsValid() && unlockAt > lockAt && len(clears) > 0 && len(discards) > 0
		for _, p := range append(slices.Clone(clears), discards...) {
			if p < unlockAt {
				ok = false
			}
		}
		if !ok {
			lines := func(ps ...token.Pos) (out []int) {
				for _, p := range ps {
					if p.IsValid() {
						out = append(out, fset.Position(p).Line)
					}
				}
				return out
			}
			t.Errorf("endTail no longer takes %s.mu exclusively (Lock, then Unlock), on the side where the subscriber went back (%s), after that read and before it clears inTail and discards the queue (broker.go lines: read %v, Lock %v, Unlock %v, clears %v, discards %v): the barrier must wait out a PublishPrepared that read catchingUp before the flip while its send can still find the queue full and the tail mark set; re-prove it and %s", recv, back, lines(backAt), lines(lockAt), lines(unlockAt), lines(clears...), lines(discards...), barrierRegression1538)
		}
	})

	t.Run("fanOut", func(t *testing.T) {
		fd, _, _ := brokerFunc1538(t, "fanOut")
		sets, inFull := 0, 0
		walk1538(fd.Body, func(n ast.Node, stack []ast.Node) {
			if !setsTrue1538(n) {
				return
			}
			sets++
			// Inside the default clause of a select whose other clause sends to
			// the queue: the queue-full branch.
			for i := len(stack) - 1; i > 0; i-- {
				cc, ok := stack[i].(*ast.CommClause)
				if !ok {
					continue
				}
				if cc.Comm != nil {
					break // inside another clause
				}
				blk, _ := stack[i-1].(*ast.BlockStmt)
				var sel *ast.SelectStmt
				if i >= 2 {
					sel, _ = stack[i-2].(*ast.SelectStmt)
				}
				if blk == nil || sel == nil {
					break
				}
				for _, c := range sel.Body.List {
					if c, ok := c.(*ast.CommClause); ok {
						if s, ok := c.Comm.(*ast.SendStmt); ok && queueChan1538(s.Chan) {
							inFull++
							return
						}
					}
				}
				break
			}
		})
		if sets == 0 || sets != inFull {
			t.Errorf("fanOut sets catchingUp back to true %d times, %d of them in the queue-full branch of its queue send: the barrier relies on a subscriber going back only when its queue is full, so that a parked PublishPrepared's send then finds it full and is skipped; re-prove it and %s", sets, inFull, barrierRegression1538)
		}
	})
	// Every write of true to catchingUp in the package's source, by function:
	// fanOut's queue-full branch (checked above) and the registration of a
	// replaying subscriber, before it is in the map (main has no catchingUp).
	t.Run("catchingUp writers", func(t *testing.T) {
		allowed := map[string]bool{"fanOut": true, "replayStart": true}
		files, err := filepath.Glob("*.go")
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		found := map[string]int{}
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse %s: %v", name, err)
			}
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					if setsTrue1538(n) {
						found[fd.Name.Name]++
						if !allowed[fd.Name.Name] {
							t.Errorf("%s: %s sets catchingUp to true, and only fanOut's queue-full branch and replayStart's registration may: endTail's barrier relies on a subscriber going back to catching up only there (under pubMu, with its queue full); read the endTail comment, re-prove the barrier and %s, and add the writer to this list", fset.Position(n.Pos()), fd.Name.Name, barrierRegression1538)
						}
					}
					return true
				})
			}
		}
		for fn := range allowed {
			if found[fn] == 0 {
				t.Errorf("%s no longer sets catchingUp to true: the list of writers is stale; re-read the endTail comment and %s", fn, barrierRegression1538)
			}
		}
	})
}

// setsTrue1538 reports whether n writes true to a catchingUp field:
// Store(true), Swap(true) or CompareAndSwap(_, true).
func setsTrue1538(n ast.Node) bool {
	c, ok := n.(*ast.CallExpr)
	if !ok {
		return false
	}
	s, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	x, ok := s.X.(*ast.SelectorExpr)
	if !ok || x.Sel.Name != "catchingUp" {
		return false
	}
	arg := -1
	switch s.Sel.Name {
	case "Store", "Swap":
		arg = 0
	case "CompareAndSwap":
		arg = 1
	}
	if arg < 0 || len(c.Args) <= arg {
		return false
	}
	id, ok := c.Args[arg].(*ast.Ident)
	return !ok || id.Name != "false" // true, or anything not provably false
}
