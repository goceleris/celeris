package jwt

import (
	"bytes"
	"maps"
	"reflect"
	"strings"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/middleware/jwt/internal/jwtparse"
)

// The token and the map claims the middleware stores on the Context go back
// to their pools when the request ends (the token's OnRelease function), so
// a [celeris.Context.Copy] holds clones of them, taken at the copy: a
// TokenFromContext-style read of the copy's token, or of its claims, reads
// this request's values for as long as the copy is kept (celeris#1575).
// Claims of another type (a ClaimsFactory's or a struct template's) are made
// for each request and never recycled; the copy holds them as they are.
func init() {
	ctxkit.RegisterCopySnapshot(reflect.TypeFor[*jwtparse.Token](), func(v any) any {
		return snapshotToken(v.(*jwtparse.Token))
	})
	ctxkit.RegisterCopySnapshot(reflect.TypeFor[jwtparse.MapClaims](), func(v any) any {
		return snapshotClaims(v.(jwtparse.MapClaims))
	})
}

// snapshotClaims clones the map; its values are the parser's own (decoded
// strings, numbers, slices and maps), which the pool does not reuse.
func snapshotClaims(m jwtparse.MapClaims) jwtparse.MapClaims {
	if m == nil {
		return nil
	}
	return maps.Clone(m)
}

// snapshotToken returns a token of its own, not from the pool: Raw is a view of
// the request's Authorization value, so it is cloned, as are the header's
// strings and the signature.
func snapshotToken(t *jwtparse.Token) *jwtparse.Token {
	if t == nil {
		return nil
	}
	claims := t.Claims
	if m, ok := claims.(jwtparse.MapClaims); ok {
		claims = snapshotClaims(m)
	}
	return &jwtparse.Token{
		Raw: strings.Clone(t.Raw),
		Header: jwtparse.Header{
			Alg: strings.Clone(t.Header.Alg),
			Kid: strings.Clone(t.Header.Kid),
			Typ: strings.Clone(t.Header.Typ),
		},
		Claims:    claims,
		Method:    t.Method,
		Signature: bytes.Clone(t.Signature),
		Valid:     t.Valid,
	}
}
