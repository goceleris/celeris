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
// A change made through the snapshot is not saved (Save, Destroy, Regenerate
// and Reset panic, as on GetByID's); to change the session, do it before the
// handler returns, or Detach. The values in the data are shared, not cloned
// (celeris#1575).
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
		id:        strings.Clone(s.id),
		data:      data,
		fresh:     s.fresh,
		destroyed: s.destroyed,
		readOnly:  true,
	}
}
