package catalog

import (
	"testing"

	"iptv-steady/internal/xtream"
)

func TestArtLeadsHTTPAddressesThroughThePrefix(t *testing.T) {
	art := ArtAt("https://tv.example/art/")
	for address, want := range map[string]string{
		"https://img.example/public/images/d008":             "https://tv.example/art/https/img.example/public/images/d008",
		"https://img.example/logos/caracol.png?v=fc21902e38": "https://tv.example/art/https/img.example/logos/caracol.png?v=fc21902e38",
		"HTTP://Img.Example:8080/a b.png":                    "https://tv.example/art/http/img.example:8080/a%20b.png",
		"https://img.example":                                "https://tv.example/art/https/img.example/",
		"https://img.example/x%2Fy.jpg":                      "https://tv.example/art/https/img.example/x%2Fy.jpg",
		"":                                                   "",
		"/relative.png":                                      "/relative.png",
		"data:image/png;base64,AAAA":                         "data:image/png;base64,AAAA",
		"ftp://img.example/a.png":                            "ftp://img.example/a.png",
		"https://user:secret@img.example/a.png":              "https://user:secret@img.example/a.png",
	} {
		if got := art.URL(address); got != want {
			t.Errorf("URL(%q) = %q, want %q", address, got, want)
		}
	}
	if (Art{}).URL("https://img.example/a.png") != "https://img.example/a.png" {
		t.Fatal("the zero Art must leave addresses alone")
	}
}

func TestCatalogKnowsTheHostsOfItsArtwork(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	stream := movie("10", "Up (2009)", "1")
	stream.Icon = "https://Posters.Example/up.jpg"
	stream.Backdrop = xtream.TextList{"https://backdrops.example:8443/up.jpg"}
	built := builder.Build(sources(account{"a", map[string]string{"1": "Drama"}, []xtream.Stream{stream}}))
	for host, want := range map[string]bool{"posters.example": true, "POSTERS.example": true, "backdrops.example:8443": true, "backdrops.example": false, "elsewhere.example": false, "": false} {
		if built.HasArtHost(host) != want {
			t.Errorf("HasArtHost(%q) = %v", host, !want)
		}
	}
}

func TestListsWithLedArtworkAreKeptApart(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	stream := movie("10", "Up (2009)", "1")
	stream.Icon = "https://posters.example/up.jpg"
	section := builder.Build(sources(account{"a", map[string]string{"1": "Drama"}, []xtream.Stream{stream}})).Section(xtream.VOD)
	art := ArtAt("https://tv.example/art/")
	direct, led := decodeRows(t, section.List(Art{})), decodeRows(t, section.List(art))
	if direct[0]["stream_icon"] != "https://posters.example/up.jpg" || led[0]["stream_icon"] != "https://tv.example/art/https/posters.example/up.jpg" {
		t.Fatalf("direct %v, led %v", direct[0]["stream_icon"], led[0]["stream_icon"])
	}
	category := section.Titles[0].Categories[0]
	if rows := decodeRows(t, section.ListCategory(category, art)); rows[0]["stream_icon"] != led[0]["stream_icon"] {
		t.Fatalf("category rows = %v", rows)
	}
	if rows := decodeRows(t, section.ListCategory(category, Art{})); rows[0]["stream_icon"] != direct[0]["stream_icon"] {
		t.Fatalf("category rows = %v", rows)
	}
}
