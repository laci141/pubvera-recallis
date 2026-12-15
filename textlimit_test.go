package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTextArgLength(t *testing.T) {
	cases := []struct {
		name string
		in   string
		ok   bool
	}{
		{"500 chars", strings.Repeat("a", 500), true},
		{"501 chars", strings.Repeat("a", 501), false},
		// 500 two-byte characters are 1000 bytes: the limit counts characters.
		{"500 accented", strings.Repeat("á", 500), true},
		{"501 accented", strings.Repeat("á", 501), false},
		{"spaces around do not count", "  " + strings.Repeat("a", 500) + "  ", true},
	}
	for _, c := range cases {
		_, err := textArg("drug", c.in)
		if c.ok && err != nil {
			t.Errorf("%s: unexpected error %v", c.name, err)
		}
		if !c.ok {
			if err == nil {
				t.Errorf("%s: expected an error", c.name)
			} else if err.Error() != "drug is too long (max 500 characters)" {
				t.Errorf("%s: got %q", c.name, err.Error())
			}
		}
	}
}

// Every API handler rejects an over-long text field with 400 before any CLI
// process starts (a 502 would mean validation passed).
func TestAPIRejectsLongText(t *testing.T) {
	missingCLI(t)
	long := strings.Repeat("a", 501)
	for _, c := range []struct {
		path, body string
		fn         func(http.ResponseWriter, *http.Request)
		field      string
	}{
		{"/api/check", `{"drug":"` + long + `"}`, handleCheck, "drug"},
		{"/api/firm", `{"firm":"` + long + `"}`, handleFirm, "firm"},
		{"/api/reference", `{"recall_number":"` + long + `"}`, handleReference, "recall_number"},
	} {
		rec := httptest.NewRecorder()
		c.fn(rec, httptest.NewRequest(http.MethodPost, c.path, strings.NewReader(c.body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", c.path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), c.field+" is too long (max 500 characters)") {
			t.Errorf("%s: body %q", c.path, rec.Body.String())
		}
	}
}
