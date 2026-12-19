package backend

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alllexey-dev/itmo-widgets-agent/internal/watch"
)

const (
	sheetID   = "synthetic_sheet_id_42"
	header    = "1111111111111111111111111111111111111111111111111111111111111111"
	plan      = `{"sheetId":"` + sheetID + `","cells":[{"gid":1,"column":3,"headerHash":"` + header + `"}]}`
	sheetData = `{"success":true,"data":[` + plan + `],"error":null}`
)

func TestWatchSheetsReadsTheLatestCompletePlanWithoutAnOwnerOrCursor(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.RequestURI != "/api/client/sheets" ||
			r.Header.Get("Authorization") != "Bearer iwc_synthetic" || r.ContentLength != 0 ||
			r.Header.Get("X-Client") != "kind=agent" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected request")
		}
		switch calls.Add(1) {
		case 1:
			io.WriteString(w, sheetData)
		case 2:
			io.WriteString(w, strings.NewReplacer(`"gid":1`, `"gid":0`, `"column":3`, `"column":0`).Replace(sheetData))
		default:
			io.WriteString(w, `{"success":true,"data":[]}`)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), XClient: "kind=agent"}
	if _, err := c.WatchSheets(t.Context()); err == nil {
		t.Fatal("sent a request without a connection")
	}
	c = c.WithToken("iwc_synthetic")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.WatchSheets(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal("lost cancellation")
	}
	for _, want := range [][]watch.SheetPlan{
		{{SheetID: sheetID, Cells: []watch.SheetCell{{GID: 1, Column: 3, HeaderHash: header}}}},
		{{SheetID: sheetID, Cells: []watch.SheetCell{{GID: 0, Column: 0, HeaderHash: header}}}},
		{},
	} {
		got, err := c.WatchSheets(t.Context())
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("wrong plan: %v", err)
		}
	}
	if calls.Load() != 3 {
		t.Fatal("expected one GET per poll")
	}
}

func TestWatchSheetsDoesNotTurnAnIncompleteReplyIntoADeletion(t *testing.T) {
	for _, reply := range []string{
		"<html>login</html>", `{"success":true}`, `{"success":true,"data":null}`,
		`{"success":true,"data":[` + plan + `,{}]}`, sheetData + sheetData,
		strings.Replace(sheetData, `"gid":1,`, "", 1),
		strings.Replace(sheetData, `"column":3`, `"column":null`, 1),
		strings.Replace(sheetData, `"column":3`, `"column":-1`, 1),
		strings.Replace(sheetData, header, "private-value", 1),
		strings.Replace(sheetData, sheetID, "../private-value", 1),
		sheetData + strings.Repeat(" ", 2<<20),
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, reply)
		}))
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: "iwc_private-value"}
		got, err := c.WatchSheets(t.Context())
		srv.Close()
		if got != nil || err == nil || strings.Contains(err.Error(), "private-value") {
			t.Fatal("accepted an incomplete plan or exposed a response")
		}
	}
}

func TestWatchSheetsRejectsRedirectsAndRevocation(t *testing.T) {
	for _, status := range []int{206, 302, 401, 403, 429} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/client/sheets" {
				t.Error("followed a login redirect")
			}
			w.Header().Set("Location", "/login")
			w.WriteHeader(status)
			if status == 206 {
				io.WriteString(w, sheetData)
			} else {
				io.WriteString(w, `{"success":false,"error":{"code":"private-value"}}`)
			}
		}))
		c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: "iwc_private-value"}
		got, err := c.WatchSheets(t.Context())
		srv.Close()
		if got != nil || StatusOf(err) != status || strings.Contains(err.Error(), "private-value") {
			t.Fatalf("bad failure for status %d", status)
		}
	}
}
