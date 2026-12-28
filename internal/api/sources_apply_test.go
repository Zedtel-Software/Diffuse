package api

import "testing"

func TestIsWeb(t *testing.T) {
	if !isWeb("https://tv.example/list.m3u") || isWeb("file:///etc/passwd") || isWeb("") {
		t.Fatal("only web addresses are fetched")
	}
}

func TestGuideIn(t *testing.T) {
	got := guideIn([]byte("#EXTM3U url-tvg=\"https://tv.example/xmltv.xml\"\n#EXTINF:-1,One\n"))
	if got != "https://tv.example/xmltv.xml" || guideIn([]byte("#EXTM3U\n")) != "" {
		t.Fatal(got)
	}
}
