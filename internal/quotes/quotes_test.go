package quotes

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIndexAndSearch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != `MediaBrowser Token="k"` {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/Items" && r.URL.Query().Get("startIndex") == "0":
			io.WriteString(w, `{"Items":[{"Id":"a","Name":"Pilot","Type":"Episode","SeriesName":"Show","ParentIndexNumber":1,"IndexNumber":2,
				"MediaSources":[{"Id":"m","MediaStreams":[{"Type":"Subtitle","Index":3,"Language":"eng","IsTextSubtitleStream":true}]}]}]}`)
		case r.URL.Path == "/Items":
			io.WriteString(w, `{"Items":[]}`)
		case r.URL.Path == "/Videos/a/m/Subtitles/3/0/Stream.srt":
			io.WriteString(w, "1\r\n00:00:05,500 --> 00:00:07,000\r\n<i>I don't know,</i>\r\n\r\n2\r\n00:01:00,000 --> 00:01:02,000\r\nman of the house.\r\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	x := &Index{URL: srv.URL, Key: "k", Dir: dir, Log: log}
	if err := x.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	hits := x.Search("dont know man", 10)
	if len(hits) != 1 || hits[0].Start != 5.5 || hits[0].Show != "Show S1E2" || !strings.HasSuffix(hits[0].Text, "of the house.") {
		t.Fatalf("hits = %+v", hits)
	}
	if hits := x.Search("house", 10); len(hits) != 1 || hits[0].Start != 60 {
		t.Fatalf("second line: %+v", hits)
	}
	again := &Index{Dir: dir, Log: log}
	again.loadCache()
	if again.Status().Items != 1 {
		t.Fatal("the cache didn't reload")
	}
}
