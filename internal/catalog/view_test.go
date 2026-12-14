package catalog

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"iptv-steady/internal/xtream"
)

func decodeRows(t *testing.T, payload Payload) []map[string]any {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(payload.Compressed))
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if err := json.NewDecoder(reader).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func titleNamed(section *Section, name string) *Title {
	for _, t := range section.Titles {
		if t.Name == name {
			return t
		}
	}
	return nil
}

func scopedSources() []Source {
	films := sources(
		account{"first", map[string]string{"1": "Drama", "2": "Karaoke"}, []xtream.Stream{
			{StreamID: "10", Name: "Matrix (1999)", CategoryID: "1", Extension: "mkv"},
			{StreamID: "11", Name: "Up (2009)", CategoryID: "1", Extension: "mkv"},
		}},
		account{"second", map[string]string{"1": "Action", "2": "Karaoke"}, []xtream.Stream{
			{StreamID: "20", Name: "Matrix (1999)", CategoryID: "1", Extension: "mp4"},
			{StreamID: "21", Name: "Alien (1979)", CategoryID: "1", Extension: "mp4"},
			{StreamID: "22", Name: "Up (2009)", CategoryID: "2", Extension: "mp4"},
		}},
	)
	channels := []Source{colombianChannels("first", "30", "Caracol"), colombianChannels("second", "40", "Caracol")}
	for i := range films {
		films[i].Data.Categories[xtream.Live] = channels[i].Data.Categories[xtream.Live]
		films[i].Data.Streams[xtream.Live] = channels[i].Data.Streams[xtream.Live]
		films[i].Data.FetchedAt = time.Now()
	}
	return withTags(films, map[string]string{"first": "A", "second": "B"})
}

func TestAScopeSeesWhatItsAccountsCarryUnderTheNumbersEveryoneSees(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	catalog := builder.Build(scopedSources())
	whole := catalog.Section(xtream.VOD)
	scope := ScopeOf([]string{"second"})

	view := whole.View(scope)

	if got := names(view); !slices.Equal(got, []string{"Alien (1979)", "Matrix (1999)"}) {
		t.Fatalf("titles = %v: Up is listed only in a hidden category on the second account", got)
	}
	if view != whole.View(ScopeOf([]string{"second", "second"})) {
		t.Fatal("the same scope built its view twice")
	}
	if whole.View(Scope{}) != whole {
		t.Fatal("the scope of every account should see the whole section")
	}
	matrix := titleNamed(whole, "Matrix (1999)")
	if len(matrix.CategoriesIn(Scope{})) != 2 || len(matrix.CategoriesIn(scope)) != 1 {
		t.Fatalf("categories: whole %v, scoped %v", matrix.CategoriesIn(Scope{}), matrix.CategoriesIn(scope))
	}
	if got := categoryNamesOf(view); !slices.Equal(got, []string{"Action"}) {
		t.Fatalf("categories = %v: Drama holds nothing of the second account", got)
	}
	rows := decodeRows(t, view.List(Art{}))
	for _, row := range rows {
		title := whole.Lookup(int64(row["stream_id"].(float64)))
		if title == nil || title.Name != row["name"] {
			t.Fatalf("row %v has no title of that number in the whole section", row)
		}
		if row["container_extension"] != "mp4" || row["category_id"] != jsonID(matrix.CategoriesIn(scope)[0]) {
			t.Fatalf("row %v: the extension and category should be the second account's", row)
		}
	}
	if len(decodeRows(t, view.ListCategory(matrix.CategoriesIn(Scope{})[0], Art{}))) != 0 {
		t.Fatal("the view listed titles in a category its accounts do not list them in")
	}
	if matrix.ExtensionIn(scope) != "mp4" || matrix.ExtensionIn(Scope{}) != "mkv" {
		t.Fatalf("extensions: scoped %s, whole %s", matrix.ExtensionIn(scope), matrix.ExtensionIn(Scope{}))
	}
	if copies := matrix.CopiesIn(scope); len(copies) != 1 || copies[0].Account != "second" {
		t.Fatalf("copies = %+v", copies)
	}

	live := catalog.Section(xtream.Live)
	channel := live.Titles[0]
	if channel.Name != "Caracol [A+B]" || live.NameIn(channel, scope) != "Caracol [B]" {
		t.Fatalf("names: whole %q, scoped %q", channel.Name, live.NameIn(channel, scope))
	}
	if rows := decodeRows(t, live.View(scope).List(Art{})); rows[0]["name"] != "Caracol [B]" {
		t.Fatalf("channel row = %v", rows[0])
	}
}

func jsonID(id int64) string {
	encoded, _ := json.Marshal(id)
	return string(encoded)
}
