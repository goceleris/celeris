package celeris_test

import (
	"net/http"
	"net/http/httptest"
)

func newRec() *httptest.ResponseRecorder { return httptest.NewRecorder() }
func mustReq() *http.Request             { return httptest.NewRequest("GET", "/h", nil) }
