package jwtparse

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"
)

// maxTokenSize is the maximum allowed length of a raw JWT token string (16KB).
const maxTokenSize = 16 * 1024

// Token represents a parsed JWT.
type Token struct {
	Raw       string
	Header    Header
	Claims    Claims
	Method    SigningMethod
	Signature []byte
	Valid     bool

	// onReleaseFn is a pre-bound method value to ReleaseFromContext,
	// stored so jwt middleware can register it with Context.OnRelease
	// without materialising a fresh closure per request. Lazy-bound on
	// first Middleware use — sync.Pool's New cannot do it directly
	// because ReleaseFromContext references tokenPool (init cycle).
	onReleaseFn func()
}

// ReleaseFromContext returns t and its MapClaims (if any) to their
// respective pools. Designed to be registered as-is with
// Context.OnRelease so the middleware hot path does not materialise a
// closure capturing the context.
func (t *Token) ReleaseFromContext() {
	if t == nil {
		return
	}
	if m, ok := t.Claims.(MapClaims); ok {
		ReleaseMapClaims(m)
	}
	ReleaseToken(t)
}

// OnReleaseFn returns (and lazily binds) the cached method value for
// Context.OnRelease registration. The caller is responsible for
// ensuring the returned value is used only for the token's current
// life-cycle.
func (t *Token) OnReleaseFn() func() {
	if t.onReleaseFn == nil {
		t.onReleaseFn = t.ReleaseFromContext
	}
	return t.onReleaseFn
}

// Header is the JOSE header of a JWT.
type Header struct {
	Alg string `json:"alg"`
	Kid string `json:"kid,omitempty"`
	Typ string `json:"typ,omitempty"`
}

var tokenPool = sync.Pool{New: func() any { return &Token{} }}

// Pooled 1024-byte scratch buffers for the claims JSON and signature
// decoders. Stack allocation of [1024]byte inside ParseWithClaims
// escapes to heap because the slice is passed through interface
// methods (Claims.UnmarshalClaims, SigningMethod.Verify) that force
// heap escape. A pool lets us reuse those 2 KiB per call.
var claimsBufPool = sync.Pool{New: func() any { b := make([]byte, 1024); return &b }}
var sigBufPool = sync.Pool{New: func() any { b := make([]byte, 1024); return &b }}

func acquireToken() *Token {
	t := tokenPool.Get().(*Token)
	t.Raw = ""
	t.Header = Header{}
	t.Claims = nil
	t.Method = nil
	t.Signature = nil
	t.Valid = false
	return t
}

// ReleaseToken returns a Token to the pool for reuse.
func ReleaseToken(t *Token) {
	if t == nil {
		return
	}
	t.Raw = ""
	t.Header = Header{}
	t.Claims = nil
	t.Method = nil
	t.Signature = nil
	t.Valid = false
	tokenPool.Put(t)
}

var mapClaimsPool = sync.Pool{New: func() any { return make(MapClaims, 8) }}

// AcquireMapClaims returns a cleared MapClaims from the pool.
func AcquireMapClaims() MapClaims {
	m := mapClaimsPool.Get().(MapClaims)
	clear(m)
	return m
}

// ReleaseMapClaims returns a MapClaims to the pool for reuse.
func ReleaseMapClaims(m MapClaims) {
	if m == nil {
		return
	}
	clear(m)
	mapClaimsPool.Put(m)
}

// Keyfunc is called during parsing to supply the key for signature verification.
type Keyfunc func(token *Token) (any, error)

// ParserOption configures a [Parser].
type ParserOption func(*Parser)

// WithValidMethods restricts which signing algorithms are accepted.
func WithValidMethods(methods []string) ParserOption {
	return func(p *Parser) {
		p.validMethods = make(map[string]struct{}, len(methods))
		for _, m := range methods {
			p.validMethods[m] = struct{}{}
		}
	}
}

// WithLeeway adds a time leeway for exp/nbf/iat validation. It applies to
// MapClaims, RegisteredClaims and a claims struct that embeds RegisteredClaims.
func WithLeeway(d time.Duration) ParserOption {
	return func(p *Parser) {
		p.leeway = d
	}
}

// WithIssuer requires the token to have the specified issuer. This check needs
// a claims type that embeds jwt.RegisteredClaims (or MapClaims); with any
// other claims type the middleware refuses to be constructed and the parser
// refuses every token.
func WithIssuer(iss string) ParserOption {
	return func(p *Parser) {
		p.issuer = iss
	}
}

// WithAudience requires the token to contain the specified audience. This
// check needs a claims type that embeds jwt.RegisteredClaims (or MapClaims).
func WithAudience(aud string) ParserOption {
	return func(p *Parser) {
		p.audience = aud
	}
}

// WithSubject requires the token to have the specified subject. This check
// needs a claims type that embeds jwt.RegisteredClaims (or MapClaims).
func WithSubject(sub string) ParserOption {
	return func(p *Parser) {
		p.subject = sub
	}
}

// Parser is a JWT token parser.
type Parser struct {
	validMethods map[string]struct{}
	leeway       time.Duration
	issuer       string
	audience     string
	subject      string
}

// NewParser creates a new JWT parser with the given options.
func NewParser(opts ...ParserOption) *Parser {
	p := &Parser{}
	for _, o := range opts {
		o(p)
	}
	return p
}

// Leeway returns the configured exp/nbf/iat leeway. Zero when no
// WithLeeway option was supplied.
func (p *Parser) Leeway() time.Duration { return p.leeway }

// Parse parses a token string into MapClaims.
func (p *Parser) Parse(tokenString string, keyFunc Keyfunc) (*Token, error) {
	return p.ParseWithClaims(tokenString, MapClaims{}, keyFunc)
}

// ParseWithClaims parses a token string and unmarshals claims into the provided Claims value.
func (p *Parser) ParseWithClaims(tokenString string, claims Claims, keyFunc Keyfunc) (*Token, error) {
	// 0. Reject oversized tokens.
	if len(tokenString) > maxTokenSize {
		return nil, ErrTokenMalformed
	}

	// 1. Find dots (zero-alloc splitting).
	dot1 := strings.IndexByte(tokenString, '.')
	if dot1 < 0 {
		return nil, ErrTokenMalformed
	}
	rest := tokenString[dot1+1:]
	dot2 := strings.IndexByte(rest, '.')
	if dot2 < 0 {
		return nil, ErrTokenMalformed
	}
	dot2 += dot1 + 1

	// Reject tokens with more than 3 segments.
	if strings.IndexByte(tokenString[dot2+1:], '.') >= 0 {
		return nil, ErrTokenMalformed
	}

	// 2. Decode header into stack buffer; fall back to heap for large headers.
	headerSeg := tokenString[:dot1]
	var headerBytes []byte
	var headerBuf [256]byte
	hn, err := base64Decode(headerBuf[:], headerSeg)
	if err != nil {
		if base64.RawURLEncoding.DecodedLen(len(headerSeg)) > len(headerBuf) {
			headerBytes, err = base64DecodeAlloc(headerSeg)
			if err != nil {
				return nil, ErrTokenMalformed
			}
		} else {
			return nil, ErrTokenMalformed
		}
	}
	if headerBytes == nil {
		headerBytes = headerBuf[:hn]
	}

	var header Header
	if err := parseHeader(headerBytes, &header); err != nil {
		return nil, ErrTokenMalformed
	}

	// 3. Reject alg:none.
	if header.Alg == "" || strings.EqualFold(header.Alg, "none") {
		return nil, ErrAlgNone
	}

	// 4. Look up signing method.
	method, ok := GetSigningMethod(header.Alg)
	if !ok {
		return nil, fmt.Errorf("%w: signing method %s is not registered", ErrTokenUnverifiable, header.Alg)
	}
	if p.validMethods != nil {
		if _, ok := p.validMethods[header.Alg]; !ok {
			return nil, fmt.Errorf("%w: signing method %s is not allowed", ErrTokenUnverifiable, header.Alg)
		}
	}

	// 5. Decode claims. Pool-backed 1024-byte buffer for MapClaims (typical
	// JWT claims < 1KB); fall back to heap allocation when the decoded
	// payload exceeds the buffer. A plain stack [1024]byte escapes via the
	// Claims interface call — the pool amortizes that instead.
	claimsSeg := tokenString[dot1+1 : dot2]
	if _, ok := claims.(MapClaims); ok {
		var claimsData []byte
		claimsBufPtr := claimsBufPool.Get().(*[]byte)
		claimsBuf := *claimsBufPtr
		cn, cerr := base64Decode(claimsBuf, claimsSeg)
		if cerr != nil {
			if base64.RawURLEncoding.DecodedLen(len(claimsSeg)) > len(claimsBuf) {
				claimsData, cerr = base64DecodeAlloc(claimsSeg)
				if cerr != nil {
					claimsBufPool.Put(claimsBufPtr)
					return nil, ErrTokenMalformed
				}
			} else {
				claimsBufPool.Put(claimsBufPtr)
				return nil, ErrTokenMalformed
			}
		}
		if claimsData == nil {
			claimsData = claimsBuf[:cn]
		}
		err := unmarshalClaims(claimsData, claims)
		claimsBufPool.Put(claimsBufPtr)
		if err != nil {
			return nil, ErrTokenMalformed
		}
	} else {
		claimsBytes, err := base64DecodeAlloc(claimsSeg)
		if err != nil {
			return nil, ErrTokenMalformed
		}
		if err := unmarshalClaims(claimsBytes, claims); err != nil {
			return nil, ErrTokenMalformed
		}
	}

	// 6. Decode signature into pool-backed buffer (1024B covers RSA-4096);
	// fall back to heap for unusually large signatures. Plain stack buffer
	// escapes via SigningMethod.Verify's interface call; the pool amortizes.
	sigSeg := tokenString[dot2+1:]
	var sigBytes []byte
	sigBufPtr := sigBufPool.Get().(*[]byte)
	sigBuf := *sigBufPtr
	defer sigBufPool.Put(sigBufPtr)
	sn, err := base64Decode(sigBuf, sigSeg)
	if err != nil {
		if base64.RawURLEncoding.DecodedLen(len(sigSeg)) > len(sigBuf) {
			sigBytes, err = base64DecodeAlloc(sigSeg)
			if err != nil {
				return nil, ErrTokenMalformed
			}
		} else {
			return nil, ErrTokenMalformed
		}
	}
	if sigBytes == nil {
		sigBytes = sigBuf[:sn]
	}
	sig := sigBytes

	// 7. Build token, call keyfunc.
	token := acquireToken()
	token.Raw = tokenString
	token.Header = header
	token.Claims = claims
	token.Method = method

	key, err := keyFunc(token)
	if err != nil {
		return token, &wrapErr{outer: ErrTokenUnverifiable, inner: err}
	}

	// 8. Verify signature. signingInput is a substring of tokenString (zero alloc).
	signingInput := tokenString[:dot2]
	if err := method.Verify(signingInput, sig, key); err != nil {
		return token, &wrapErr{outer: ErrTokenSignatureInvalid, inner: err}
	}
	// 9. Validate claims with leeway support. A claims struct whose embedded
	// *RegisteredClaims is nil (the token carried no registered claim) has
	// its Valid called under a recover; see validNilEmbedded and
	// errNilEmbeddedRegistered.
	var verr error
	if embeddedRegisteredNil(claims) {
		verr = validNilEmbedded(claims)
	} else {
		verr = claims.Valid()
	}
	if err := verr; err != nil {
		if p.leeway > 0 && isTimeError(err) {
			if rerr := validateClaimsWithLeeway(claims, p.leeway); rerr != nil {
				return token, rerr
			}
		} else {
			return token, err
		}
	}

	// 10. Parser-level issuer/audience checks. checkIssuer, checkAudience and
	// checkSubject are the small checks for the built-in claims types, inlined
	// here as before (false for any other type); the *Error functions run only
	// when they say no: they read the caller's own struct and build the error.
	if p.issuer != "" && !p.checkIssuer(claims) {
		if err := p.issuerError(claims); err != nil {
			return token, err
		}
	}
	if p.audience != "" && !p.checkAudience(claims) {
		if err := p.audienceError(claims); err != nil {
			return token, err
		}
	}
	if p.subject != "" && !p.checkSubject(claims) {
		if err := p.subjectError(claims); err != nil {
			return token, err
		}
	}

	token.Valid = true
	return token, nil
}

// registeredPointer and registeredValue are satisfied by every claims type
// that embeds [RegisteredClaims], by value or by pointer, at any depth: the
// methods are promoted from the embedded field. They are unexported so no type
// outside this package can implement them any other way, which makes embedding
// RegisteredClaims the one rule for reading the registered claims from a
// caller's own struct.
//
// RegisteredOf uses them only when no pointer lies between the claims value
// and its RegisteredClaims (a promoted method would dereference such a
// pointer). registeredPointer is tried first: through an embedded
// *RegisteredClaims that is nil it returns nil, and it copies nothing.
// registeredValue only serves a struct that embeds RegisteredClaims by value
// and is itself passed by value, which the pointer method set does not reach.
type registeredPointer interface {
	registeredClaimsPtr() *RegisteredClaims
}

type registeredValue interface {
	registeredClaims() RegisteredClaims
}

// RegisteredOf returns the embedded registered claims of a claims type. The
// result is nil, with ok true, when a pointer on the way to them is nil (the
// embedded *RegisteredClaims, or a pointer to a struct that embeds it): the
// token has no registered claims and every claim is absent. ok is false when
// the type embeds nothing readable.
//
// When no pointer lies between the claims value and its RegisteredClaims, the
// promoted methods are used. Otherwise the path is walked with reflect, so a
// nil intermediate pointer is seen instead of dereferenced.
func RegisteredOf(claims Claims) (rc *RegisteredClaims, ok bool) {
	p := registeredPathOf(reflect.TypeOf(claims))
	if !p.ok {
		return nil, false
	}
	if p.throughPointer {
		return walkRegistered(claims, p), true
	}
	if c, isPtr := claims.(registeredPointer); isPtr {
		return c.registeredClaimsPtr(), true
	}
	if c, isVal := claims.(registeredValue); isVal {
		v := c.registeredClaims()
		return &v, true
	}
	return nil, false
}

// errUnreadableClaims is returned when a claims type is neither one of the
// built-in types nor embeds RegisteredClaims, so the check cannot read the
// claim. It stays a match for the check's sentinel (errors.Is) and says how to
// fix the type.
func errUnreadableClaims(sentinel error, claims Claims, option string) error {
	return &wrapErr{outer: sentinel, inner: unreadableClaims(claims, option)}
}

func unreadableClaims(claims Claims, option string) error {
	return fmt.Errorf("claims type %T does not embed RegisteredClaims, so %s cannot read the claim; embed jwt.RegisteredClaims in it", claims, option)
}

// embeddedRegisteredNil reports whether claims is a struct that embeds a
// *RegisteredClaims left nil by decoding (the token has none of the
// registered claims). The built-in types are never in this state.
func embeddedRegisteredNil(claims Claims) bool {
	switch claims.(type) {
	case *RegisteredClaims, RegisteredClaims, MapClaims:
		return false
	}
	rc, ok := RegisteredOf(claims)
	return ok && rc == nil
}

// validNilEmbedded calls Valid on a claims struct whose embedded
// *RegisteredClaims is nil. If Valid returns, it is the struct's own Valid
// (or one that is safe on the nil pointer) and its answer stands. If it
// panics, which the Valid promoted from the nil *RegisteredClaims does, the
// token is refused with errNilEmbeddedRegistered. Only this case is
// recovered: a panic in Valid for any other claims value is not caught here.
func validNilEmbedded(claims Claims) (err error) {
	defer func() {
		// A Valid that panics with http.ErrAbortHandler here also becomes
		// this refusal (a 401) rather than an aborted response.
		if r := recover(); r != nil {
			err = errNilEmbeddedRegistered(claims)
		}
	}()
	return claims.Valid()
}

// errNilEmbeddedRegistered is the refusal of a token that carries no
// registered claims when the claims type reaches its RegisteredClaims through
// a pointer and its Valid cannot run on that nil pointer. It says what the
// token lacks and how to accept such tokens. It wraps no sentinel of this
// package (errors.Is matches none of them), so the middleware classifies it
// as ErrTokenInvalid, a 401.
func errNilEmbeddedRegistered(claims Claims) error {
	return fmt.Errorf("the token carries no registered claims: claims type %T embeds RegisteredClaims through a pointer, which stays nil for such a token, and its Valid could not validate it; to accept such tokens, embed RegisteredClaims by value or give %T a Valid of its own that does not read through the nil pointer", claims, claims)
}

// errAbsentRegistered is the issuer, audience or subject refusal for a claims
// struct whose embedded *RegisteredClaims is nil: the claim is absent, as for
// any other type, and the text says why.
func errAbsentRegistered(sentinel error, claims Claims) error {
	return &wrapErr{outer: sentinel, inner: fmt.Errorf("the token has no registered claims (claims type %T has a nil pointer on the way to its RegisteredClaims)", claims)}
}

// ChecksRegisteredClaims reports whether the parser has an issuer, audience
// or subject option, that is, whether it needs to read registered claims
// from the caller's claims type. A function, not a method, so Parser's
// exported method set (and api/) does not change.
func ChecksRegisteredClaims(p *Parser) bool {
	return p.issuer != "" || p.audience != "" || p.subject != ""
}

// CheckClaimsType returns an error when the parser has an issuer, audience or
// subject option and claims is of a type those checks cannot read: not
// MapClaims, not RegisteredClaims and not a struct embedding RegisteredClaims.
// The middleware calls it once at construction so the misconfiguration fails
// there rather than as a refusal on every request. The text matches the
// per-request error.
func CheckClaimsType(p *Parser, claims Claims) error {
	if claims == nil {
		return nil
	}
	switch claims.(type) {
	case *RegisteredClaims, RegisteredClaims, MapClaims:
		return nil
	}
	// The type decides, not the value: a typed nil template or a struct whose
	// embedded pointers are still nil is checked the same way.
	if registeredPathOf(reflect.TypeOf(claims)).ok {
		return nil
	}
	switch {
	case p.issuer != "":
		return unreadableClaims(claims, "WithIssuer")
	case p.audience != "":
		return unreadableClaims(claims, "WithAudience")
	case p.subject != "":
		return unreadableClaims(claims, "WithSubject")
	}
	return nil
}

func (p *Parser) checkIssuer(claims Claims) bool {
	switch c := claims.(type) {
	case *RegisteredClaims:
		return c.Issuer == p.issuer
	case RegisteredClaims:
		return c.Issuer == p.issuer
	case MapClaims:
		iss, _ := c["iss"].(string)
		return iss == p.issuer
	}
	return false
}

func (p *Parser) checkAudience(claims Claims) bool {
	switch c := claims.(type) {
	case *RegisteredClaims:
		for _, a := range c.Audience {
			if a == p.audience {
				return true
			}
		}
	case RegisteredClaims:
		for _, a := range c.Audience {
			if a == p.audience {
				return true
			}
		}
	case MapClaims:
		switch aud := c["aud"].(type) {
		case string:
			return aud == p.audience
		case []any:
			for _, a := range aud {
				if s, ok := a.(string); ok && s == p.audience {
					return true
				}
			}
		}
	}
	return false
}

func (p *Parser) checkSubject(claims Claims) bool {
	switch c := claims.(type) {
	case *RegisteredClaims:
		return c.Subject == p.subject
	case RegisteredClaims:
		return c.Subject == p.subject
	case MapClaims:
		sub, _ := c["sub"].(string)
		return sub == p.subject
	}
	return false
}

func (p *Parser) issuerError(claims Claims) error {
	switch c := claims.(type) {
	case *RegisteredClaims:
		if c.Issuer == p.issuer {
			return nil
		}
	case RegisteredClaims:
		if c.Issuer == p.issuer {
			return nil
		}
	case MapClaims:
		if iss, _ := c["iss"].(string); iss == p.issuer {
			return nil
		}
	default:
		rc, ok := RegisteredOf(claims)
		if !ok {
			return errUnreadableClaims(ErrInvalidIssuer, claims, "WithIssuer")
		}
		if rc == nil {
			return errAbsentRegistered(ErrInvalidIssuer, claims)
		}
		if rc.Issuer == p.issuer {
			return nil
		}
	}
	return ErrInvalidIssuer
}

func (p *Parser) audienceError(claims Claims) error {
	switch c := claims.(type) {
	case *RegisteredClaims:
		if p.hasAudience(c.Audience) {
			return nil
		}
	case RegisteredClaims:
		if p.hasAudience(c.Audience) {
			return nil
		}
	case MapClaims:
		switch aud := c["aud"].(type) {
		case string:
			if aud == p.audience {
				return nil
			}
		case []any:
			for _, a := range aud {
				if s, ok := a.(string); ok && s == p.audience {
					return nil
				}
			}
		}
	default:
		rc, ok := RegisteredOf(claims)
		if !ok {
			return errUnreadableClaims(ErrInvalidAudience, claims, "WithAudience")
		}
		if rc == nil {
			return errAbsentRegistered(ErrInvalidAudience, claims)
		}
		if p.hasAudience(rc.Audience) {
			return nil
		}
	}
	return ErrInvalidAudience
}

func (p *Parser) hasAudience(aud Audience) bool {
	for _, a := range aud {
		if a == p.audience {
			return true
		}
	}
	return false
}

func (p *Parser) subjectError(claims Claims) error {
	switch c := claims.(type) {
	case *RegisteredClaims:
		if c.Subject == p.subject {
			return nil
		}
	case RegisteredClaims:
		if c.Subject == p.subject {
			return nil
		}
	case MapClaims:
		if sub, _ := c["sub"].(string); sub == p.subject {
			return nil
		}
	default:
		rc, ok := RegisteredOf(claims)
		if !ok {
			return errUnreadableClaims(ErrInvalidSubject, claims, "WithSubject")
		}
		if rc == nil {
			return errAbsentRegistered(ErrInvalidSubject, claims)
		}
		if rc.Subject == p.subject {
			return nil
		}
	}
	return ErrInvalidSubject
}

// SignToken creates a signed JWT string from a method, claims, and key.
func SignToken(method SigningMethod, claims Claims, key any) (string, error) {
	headerJSON, err := json.Marshal(Header{Alg: method.Alg(), Typ: "JWT"})
	if err != nil {
		return "", err
	}

	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}

	headerEnc := base64.RawURLEncoding.EncodeToString(headerJSON)
	claimsEnc := base64.RawURLEncoding.EncodeToString(claimsJSON)

	var b strings.Builder
	b.Grow(len(headerEnc) + 1 + len(claimsEnc) + 1 + base64.RawURLEncoding.EncodedLen(512))
	b.WriteString(headerEnc)
	b.WriteByte('.')
	b.WriteString(claimsEnc)
	signingInput := b.String()

	sig, err := method.Sign(signingInput, key)
	if err != nil {
		return "", err
	}

	b.WriteByte('.')
	b.WriteString(base64.RawURLEncoding.EncodeToString(sig))
	return b.String(), nil
}

// isTimeError returns true if the error is a time-related claims error.
func isTimeError(err error) bool {
	return errors.Is(err, ErrTokenExpired) ||
		errors.Is(err, ErrTokenNotValidYet) ||
		errors.Is(err, ErrTokenUsedBeforeIssued)
}

// validateClaimsWithLeeway re-validates time-based claims with a leeway applied.
func validateClaimsWithLeeway(claims Claims, leeway time.Duration) error {
	now := time.Now()
	switch c := claims.(type) {
	case *RegisteredClaims:
		if c.ExpiresAt != nil && now.After(c.ExpiresAt.Add(leeway)) {
			return ErrTokenExpired
		}
		if c.NotBefore != nil && now.Add(leeway).Before(c.NotBefore.Time) {
			return ErrTokenNotValidYet
		}
		if c.IssuedAt != nil && now.Add(leeway).Before(c.IssuedAt.Time) {
			return ErrTokenUsedBeforeIssued
		}
	case RegisteredClaims:
		if c.ExpiresAt != nil && now.After(c.ExpiresAt.Add(leeway)) {
			return ErrTokenExpired
		}
		if c.NotBefore != nil && now.Add(leeway).Before(c.NotBefore.Time) {
			return ErrTokenNotValidYet
		}
		if c.IssuedAt != nil && now.Add(leeway).Before(c.IssuedAt.Time) {
			return ErrTokenUsedBeforeIssued
		}
	case MapClaims:
		nowUnix := now.Unix()
		leewaySeconds := int64(leeway.Seconds())
		if exp, ok := c.numericClaim("exp"); ok {
			if nowUnix > exp+leewaySeconds {
				return ErrTokenExpired
			}
		}
		if nbf, ok := c.numericClaim("nbf"); ok {
			if nowUnix+leewaySeconds < nbf {
				return ErrTokenNotValidYet
			}
		}
		if iat, ok := c.numericClaim("iat"); ok {
			if nowUnix+leewaySeconds < iat {
				return ErrTokenUsedBeforeIssued
			}
		}
	default:
		// The caller's own struct. When it embeds RegisteredClaims, run its
		// Valid again with the registered times moved by the leeway, so the
		// struct's own checks all run and only the time claims are relaxed.
		// The times are put back before this returns.
		reg, ok := RegisteredOf(claims)
		if !ok {
			return claims.Valid()
		}
		if reg == nil {
			return validNilEmbedded(claims)
		}
		saved := *reg
		defer func() { *reg = saved }()
		if saved.ExpiresAt != nil {
			reg.ExpiresAt = &NumericDate{Time: saved.ExpiresAt.Add(leeway)}
		}
		if saved.NotBefore != nil {
			reg.NotBefore = &NumericDate{Time: saved.NotBefore.Add(-leeway)}
		}
		if saved.IssuedAt != nil {
			reg.IssuedAt = &NumericDate{Time: saved.IssuedAt.Add(-leeway)}
		}
		return claims.Valid()
	}
	return nil
}

// unmarshalClaims decodes JSON claims. For MapClaims it uses the minimal
// parseMapClaims (low alloc); for structured types it falls back to encoding/json.
func unmarshalClaims(data []byte, c Claims) error {
	if m, ok := c.(MapClaims); ok {
		return parseMapClaims(data, m)
	}
	return json.Unmarshal(data, c)
}

// base64Decode decodes base64url (no padding) into dst. Returns bytes written.
func base64Decode(dst []byte, src string) (int, error) {
	return base64.RawURLEncoding.Decode(dst, stringToBytes(src))
}

// base64DecodeAlloc decodes base64url (no padding), allocating the result.
func base64DecodeAlloc(src string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(src)
}
