package library

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func testLibrary(t *testing.T) *Library {
	t.Helper()
	l, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	err = l.Replace("a", []Item{
		{ID: "k1", Kind: Episode, Show: "Ramsay's Kitchen Nightmares", Title: "Bonaparte's", Season: 1, Episode: 1, Date: "2004-04-27", Seconds: 2900},
		{ID: "k0", Kind: Episode, Show: "Ramsay's Kitchen Nightmares", Title: "Unseen", Season: 0, Episode: 1, Seconds: 2900},
		{ID: "k2", Kind: Episode, Show: "Ramsay's Kitchen Nightmares", Title: "The Glass House", Season: 1, Episode: 2, Date: "2004-05-04", Seconds: 2900},
		{ID: "m1", Kind: Movie, Title: "Trailer Park Boys: The Movie", Date: "2006-10-06", Seconds: 5700, Genres: []string{"Comedy"}},
		{ID: "c1", Kind: Clip, Title: "1984", Seconds: 60, Tags: []string{"COMMERCIALS", "Apple"}},
		{ID: "c2", Kind: Clip, Title: "Pißwasser", Seconds: 31, Tags: []string{"COMMERCIALS", "GTA"}},
		{ID: "c3", Kind: Clip, Title: "Trailer Park Boys promo", Seconds: 20, Tags: []string{"COMMERCIALS", "Trailer Park Boys"}},
		{ID: "bad", Kind: Movie, Title: "Unreadable"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestSearch(t *testing.T) {
	l := testLibrary(t)
	for query, want := range map[string]string{
		`title:"Ramsay's Kitchen Nightmares"`:                             "k1 k2 k0", // specials last
		`type:episode AND show_title:"kitchen nightmares" -season:0`:      "k1 k2",
		`type:episode AND title:"Glass House"`:                            "k2",
		`type:movie AND title:"Trailer Park Boys" AND minutes:[1 TO 150]`: "m1",
		`type:movie AND minutes:[1 TO 60]`:                                "",
		`type:other_video AND tag:COMMERCIALS AND (tag:Apple OR tag:GTA)`: "c1 c2",
		`tag:COMMERCIALS AND NOT (tag:Apple OR tag:"Trailer Park Boys")`:  "c2",
		`release_date:[20040501 TO 20061231]`:                             "k2 m1",
		`year:2006 OR genre:horror`:                                       "m1",
		`nightm* bonapartes`:                                              "k1",
		`"park trailer"`:                                                  "",
	} {
		items, err := l.Search(query)
		if err != nil {
			t.Errorf("%s: %v", query, err)
			continue
		}
		got := ""
		for i, x := range items {
			if i > 0 {
				got += " "
			}
			got += x.ID
		}
		if got != want {
			t.Errorf("%s = %q, want %q", query, got, want)
		}
	}
	for _, bad := range []string{"", "  ", "(tag:a", `title:"x`, "tag:a OR", "AND tag:a", "colour:red", "type:song", "minutes:long", "minutes:[1 2]", "tag:", "a)"} {
		if _, err := l.Search(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestDescribe(t *testing.T) {
	for path, want := range map[string]Item{
		"/m/TV/Futurama/Season 02/Futurama - S02E03 - A Head in the Polls [1080p].mkv": {Kind: Episode, Show: "Futurama", Season: 2, Episode: 3, Title: "A Head in the Polls"},
		"/m/TV/the.office.3x07.branch.closing.avi":                                     {Kind: Episode, Show: "the office", Season: 3, Episode: 7, Title: "branch closing"},
		"/m/TV/Blade Runner (1982)/Blade Runner (1982).mkv":                            {Kind: Movie, Title: "Blade Runner", Date: "1982-01-01"},
		"/m/TV/Apple/Think Different.mp4":                                              {Kind: Clip, Title: "Think Different"},
	} {
		x := Describe("/m/TV", path)
		if x.Kind != want.Kind || x.Show != want.Show || x.Season != want.Season || x.Episode != want.Episode || x.Title != want.Title || x.Date != want.Date {
			t.Errorf("%s = %+v", path, x)
		}
		if x.Tags[0] != "TV" {
			t.Errorf("%s: tags %v", path, x.Tags)
		}
	}
}

func TestScanFolderAndCuts(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " isn't installed")
		}
	}
	root := filepath.Join(t.TempDir(), "COMMERCIALS")
	_ = os.MkdirAll(filepath.Join(root, "Apple"), 0o755)
	file := filepath.Join(root, "Apple", "Ad.mkv")
	// 10 minutes of grey with 2 s of black at 5:00, one frame a second.
	out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=gray:s=160x90:r=1:d=600", "-vf",
		"drawbox=c=black:t=fill:enable='between(t,300,302)'", "-g", "1", "-c:v", "mpeg4", file).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	_ = os.WriteFile(filepath.Join(root, "broken.mp4"), []byte("nope"), 0o644)
	items, err := ScanFolder(context.Background(), "ffprobe", root, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("scan: %v %+v", err, items)
	}
	x := items[0]
	if x.Seconds < 599 || x.Seconds > 601 || !x.Silent || len(x.Tags) != 2 {
		t.Errorf("item %+v", x)
	}
	points, err := FindCuts(context.Background(), "ffmpeg", x)
	if err != nil || len(points) != 1 || points[0] < 299 || points[0] > 304 {
		t.Errorf("cuts %v %v", points, err)
	}
	// Unchanged files aren't read again.
	again, err := ScanFolder(context.Background(), "/no/such/ffprobe", root, items)
	if err != nil || len(again) != 1 {
		t.Errorf("rescan: %v %v", again, err)
	}
	if _, err := ScanFolder(context.Background(), "ffprobe", root+"/missing", nil); err == nil {
		t.Error("a missing folder was accepted")
	}
}
