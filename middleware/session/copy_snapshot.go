package session

import (
	"maps"
	"reflect"
	"strings"

	"github.com/goceleris/celeris/internal/ctxkit"
)

// The session the middleware stores under ContextKey goes back to its pool
// when the request ends (returnToPool), and its data map to another pool, so a
// [celeris.Context.Copy] holds a read-only snapshot of it, taken at the copy:
// the session's ID and a copy of its data, as [Handler.GetByID] returns one.
// The snapshot is a read-only copy: every method that would change it (Set,
// Delete, Clear, SetIdleTimeout, Save, Destroy, Regenerate and Reset) panics
// before it changes anything, with a message that says so. To change the
// session, do it before the handler returns, or through Detach. The values in
// the data are shared, not cloned (celeris#1575).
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

// refuseOnCopy panics when s is the read-only copy a Context.Copy holds, before
// method changes anything. A panic rather than an error: a change made through
// a copy is never saved, and a Copy is read from goroutines, where an ignored
// error would lose the write silently.
func (s *Session) refuseOnCopy(method string) {
	if s.copySnapshot {
		panic("session: " + method + " called on a read-only copy of the session taken by Context.Copy; to change the session, do it before the handler returns, or through Detach")
	}
}
