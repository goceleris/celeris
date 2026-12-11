package celeris_test

import (
	"testing"

	"github.com/goceleris/celeris/celeristest"
)

// Account is embedded by the structs below; every source can reach its Role.
type Account struct {
	Role string `query:"role" param:"role" header:"X-Role" form:"role"`
}

// searchDashed embeds Account with `-` in every source, and keeps Term.
type searchDashed struct {
	Account `query:"-" param:"-" header:"-" form:"-"`
	Term    string `query:"q" param:"q" form:"q"`
}

// searchDashedQuery embeds Account with `-` only for the query string.
type searchDashedQuery struct {
	Account `query:"-"`
	Term    string `query:"q"`
}

// searchPlain embeds Account with no tag, the control.
type searchPlain struct {
	Account
	Term string `query:"q"`
}

// A `query:"-"` on an embedded struct leaves its fields out of the query, as
// json:"-" does for a body (#1683).
func TestBindQueryEmbeddedDashTag(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/search?q=x&role=admin",
		celeristest.WithParam("q", "x"),
		celeristest.WithParam("role", "admin"),
		celeristest.WithHeader("X-Role", "admin"),
	)
	var got searchDashed
	if err := ctx.BindQuery(&got); err != nil {
		t.Fatalf("BindQuery: %v", err)
	}
	if got.Role != "" {
		t.Errorf("Role = %q, want empty: query:\"-\" on the embedded struct must leave it unbound", got.Role)
	}
	if got.Term != "x" {
		t.Errorf("Term = %q, want x", got.Term)
	}
}

// The other sources read their own tag on the embedded struct.
func TestBindParamsAndHeaderEmbeddedDashTag(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/search?q=x&role=admin",
		celeristest.WithParam("q", "x"),
		celeristest.WithParam("role", "admin"),
		celeristest.WithHeader("X-Role", "admin"),
	)
	var got searchDashed
	if err := ctx.BindParams(&got); err != nil {
		t.Fatalf("BindParams: %v", err)
	}
	if got.Role != "" {
		t.Errorf("Role = %q after BindParams, want empty", got.Role)
	}
	if got.Term != "x" {
		t.Errorf("Term = %q after BindParams, want x", got.Term)
	}
	if err := ctx.BindHeader(&got); err != nil {
		t.Fatalf("BindHeader: %v", err)
	}
	if got.Role != "" {
		t.Errorf("Role = %q after BindHeader, want empty", got.Role)
	}
}

func TestBindFormEmbeddedDashTag(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/search",
		celeristest.WithContentType("application/x-www-form-urlencoded"),
		celeristest.WithBody([]byte("q=x&role=admin")),
	)
	var got searchDashed
	if err := ctx.BindForm(&got); err != nil {
		t.Fatalf("BindForm: %v", err)
	}
	if got.Role != "" {
		t.Errorf("Role = %q after BindForm, want empty", got.Role)
	}
	if got.Term != "x" {
		t.Errorf("Term = %q after BindForm, want x", got.Term)
	}
}

func TestBindAllEmbeddedDashTag(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/search?q=x&role=admin",
		celeristest.WithParam("q", "x"),
		celeristest.WithParam("role", "admin"),
		celeristest.WithHeader("X-Role", "admin"),
	)
	var got searchDashed
	if err := ctx.BindAll(&got); err != nil {
		t.Fatalf("BindAll: %v", err)
	}
	if got.Role != "" {
		t.Errorf("Role = %q after BindAll, want empty: every source excludes it", got.Role)
	}
	if got.Term != "x" {
		t.Errorf("Term = %q after BindAll, want x", got.Term)
	}
}

// One source tagged `-` leaves the other sources alone.
func TestEmbeddedDashTagOnlyAppliesToItsSource(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/search?q=x&role=admin",
		celeristest.WithHeader("X-Role", "admin"),
	)
	var got searchDashedQuery
	if err := ctx.BindQuery(&got); err != nil {
		t.Fatalf("BindQuery: %v", err)
	}
	if got.Role != "" {
		t.Errorf("Role = %q after BindQuery, want empty", got.Role)
	}
	if err := ctx.BindHeader(&got); err != nil {
		t.Fatalf("BindHeader: %v", err)
	}
	if got.Role != "admin" {
		t.Errorf("Role = %q after BindHeader, want admin: query:\"-\" must not affect the header tag", got.Role)
	}
}

// Without a tag on the embedded struct the fields still bind.
func TestEmbeddedWithoutTagStillBinds(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/search?q=x&role=admin")
	var got searchPlain
	if err := ctx.BindQuery(&got); err != nil {
		t.Fatalf("BindQuery: %v", err)
	}
	if got.Role != "admin" {
		t.Errorf("Role = %q, want admin: an untagged embedded struct binds as before", got.Role)
	}
	if got.Term != "x" {
		t.Errorf("Term = %q, want x", got.Term)
	}
}
