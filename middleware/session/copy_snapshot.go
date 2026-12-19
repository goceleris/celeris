package session

import (
	"maps"
	"reflect"
	"runtime"
	"strings"

	"github.com/goceleris/celeris/internal/ctxkit"
)

// The session the middleware stores under ContextKey goes back to its pool
// when the request ends (returnToPool), and its data map to another pool, so a
// [celeris.Context.Copy] holds a read-only snapshot of it, taken at the copy:
// the session's ID and a copy of its data, as [Handler.GetByID] returns one.
// The snapshot is private and never saved, and the live session is never
// affected by it. A call that would change it (Set, Delete of a key it holds,
// Clear, SetIdleTimeout, Save, Destroy, Regenerate and Reset) panics, with a
// message that says so: Save, Destroy and Regenerate before they change
// anything, the others after the snapshot's own data has been written; a Delete
// of a key it does not hold changes nothing and does not panic. To change the
// session, do it before the handler returns, or through Detach. The change is
// written to the snapshot's map before the panic, and a Copy may be read by
// several goroutines: another reader can see it, or the runtime can stop the
// process with "concurrent map read and map write" (misuse only). The values in
// the data (maps, slices, pointers stored with Set) are shared with the live
// session, not cloned (celeris#1575).
func init() {
	ctxkit.RegisterCopySnapshot(reflect.TypeFor[*Session](), func(v any) any {
		return snapshotSession(v.(*Session))
	})
}

func snapshotSession(s *Session) *Session {
	if s == nil {
		return nil
	}
	data := maps.Clone(s.data)
	if data == nil {
		data = map[string]any{}
	}
	return &Session{
		id:           strings.Clone(s.id),
		data:         data,
		fresh:        s.fresh,
		destroyed:    s.destroyed,
		readOnly:     true,
		copySnapshot: true,
	}
}

// The refusal. A mutator of the live session tests nothing for the copy: the
// copy has readOnly set and no Context, so a change it makes reaches the
// branches a live session never takes, and the refusal is in them: armBeforeSend
// (every change that calls markModified: Set, SetIdleTimeout, Clear, Reset and
// Delete of a key that is there) and the readOnly branches of Save, Destroy and
// Regenerate. A panic rather than an error: a change made through a copy is
// never saved, and a Copy is read from goroutines, where an ignored error would
// lose the write silently.
const copyRefusedTail = " called on a read-only copy of the session taken by Context.Copy; to change the session, do it before the handler returns, or through Detach"

func refuseCopyMethod(method string) {
	panic("session: " + method + copyRefusedTail)
}

// refuseCopyChange is the refusal of a change that reached markModified, which
// does not know which method the caller called: it reads it from the stack
// (the outermost exported *Session method of the calls in a row, so Reset and
// not the Clear it calls). A cold path, taken only by a misuse.
func refuseCopyChange() {
	refuseCopyMethod(calledMethod())
}

var sessionMethodPrefix = reflect.TypeFor[Session]().PkgPath() + ".(*Session)."

func calledMethod() string {
	var pcs [16]uintptr
	n := runtime.Callers(3, pcs[:]) // not Callers, calledMethod or refuseCopyChange
	frames := runtime.CallersFrames(pcs[:n])
	name := ""
	for {
		f, more := frames.Next()
		m, ok := strings.CutPrefix(f.Function, sessionMethodPrefix)
		if ok && m != "" && m[0] >= 'A' && m[0] <= 'Z' {
			name = m
		} else if !ok && name != "" {
			break
		}
		if !more {
			break
		}
	}
	if name == "" {
		return "a method that changes it"
	}
	return name
}
