//go:build linux

package celeris

import "github.com/goceleris/celeris/internal/ctxkit"

func probeMark1505(h HandlerFunc) { ctxkit.MarkStreamHandler(h) }
