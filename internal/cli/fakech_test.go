package cli

import (
	"net/http/httptest"
	"testing"
)

func newFakeCH(t *testing.T, password string, dbs ...string) (*fakeCH, string) {
	f := newFakeServer(password, dbs...)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL
}
