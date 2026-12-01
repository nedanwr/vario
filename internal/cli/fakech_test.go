package cli

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newFakeCH(t *testing.T, password string, dbs ...string) (*fakeCH, string) {
	f := newFakeServer(password, dbs...)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv.URL
}

func TestFakeRejectsUnsupportedStatements(t *testing.T) {
	f := newFakeServer("pw", "vario")
	create := "CREATE TABLE IF NOT EXISTS `vario`.`t` (\n  a String\n) ENGINE = MergeTree\nORDER BY (a)"
	if err := f.replay([]string{create, create}); err != nil {
		t.Fatalf("recreating an existing table: %v", err)
	}
	if err := f.replay([]string{"DROP TABLE `vario`.`t`"}); err == nil {
		t.Fatal("an unsupported statement was accepted")
	}
}

// A client that stalls while sending a request body must not block others.
func TestFakeStalledBodyDoesNotHoldTheLock(t *testing.T) {
	_, url := newFakeCH(t, "pw")
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "POST / HTTP/1.1\r\nHost: x\r\nX-ClickHouse-User: default\r\nX-ClickHouse-Key: pw\r\nContent-Length: 100\r\n\r\nSELECT")
	time.Sleep(100 * time.Millisecond) // the handler is now reading the body

	done := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest("POST", url, strings.NewReader("SELECT version() AS v"))
		req.Header.Set("X-ClickHouse-User", "default")
		req.Header.Set("X-ClickHouse-Key", "pw")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled request body blocked another request")
	}
}

// When a change cannot be kept, the statement fails and the server stops
// serving, so that nothing treats the unkept change as made.
func TestFakeStopsWhenAChangeCannotBeKept(t *testing.T) {
	f, url := newFakeCH(t, "pw")
	f.onChange = func(string) error { return errors.New("disk full") }
	post := func(q string) (*http.Response, error) {
		req, _ := http.NewRequest("POST", url, strings.NewReader(q))
		req.Header.Set("X-ClickHouse-User", "default")
		req.Header.Set("X-ClickHouse-Key", "pw")
		return http.DefaultClient.Do(req)
	}
	resp, err := post("CREATE DATABASE IF NOT EXISTS `vario`")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 500 || len(f.changes()) != 0 {
		t.Fatalf("status %d, changes %v", resp.StatusCode, f.changes())
	}
	if resp, err := post("SELECT version() AS v"); err == nil {
		resp.Body.Close()
		if resp.StatusCode == 200 {
			t.Fatal("the server kept serving after a change could not be kept")
		}
	}
}
