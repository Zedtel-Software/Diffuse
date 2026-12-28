package api

import (
	"encoding/json"
	"testing"
)

func TestRadioDirectory(t *testing.T) {
	var d radioDirectory
	if err := json.Unmarshal([]byte(`{"sites":{"a":{"name":"A","stream":"https://rx.test/"}},
		"web":[{"name":"W","url":"https://w.test/s"}],"terrestrial":[{"site":"a","name":"T","mhz":88.9}]}`), &d); err != nil {
		t.Fatal(err)
	}
	got := d.stations()
	if len(got) != 2 || got[0].Kind != "web" || got[1].Kind != "terrestrial" || got[1].URL != "https://rx.test/tune?mhz=88.9&mod=wfm" {
		t.Fatalf("got %+v", got)
	}
}
