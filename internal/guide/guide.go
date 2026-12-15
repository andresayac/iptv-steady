// Package guide joins the XMLTV guides of every account into one, so a channel shows programmes whichever account
// lists them, and answers players that ask for a channel's next programmes.
package guide

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/encoding/htmlindex"
)

// maxGuideBytes bounds what is read of one account's guide once unpacked.
const maxGuideBytes = 512 << 20

var (
	errNotGuide     = errors.New("answer is not an XMLTV guide")
	errNoProgrammes = errors.New("guide holds no programme")
)

// element is a channel or a programme as the account sent it, written back unchanged.
type element struct {
	attrs []xml.Attr
	inner []byte
}

// Programme is one broadcast of a channel.
type Programme struct {
	Channel     string
	Start, Stop time.Time
	Title       string
	Description string
	Language    string
	raw         element
}

// parsed is one account's guide.
type parsed struct {
	channels   []string
	channel    map[string]element
	names      map[string][]string
	programmes map[string][]Programme
}

type xmlChannel struct {
	Attrs []xml.Attr `xml:",any,attr"`
	Names []xmlText  `xml:"display-name"`
	Inner []byte     `xml:",innerxml"`
}

type xmlText struct {
	Lang string `xml:"lang,attr"`
	Text string `xml:",chardata"`
}

type xmlProgramme struct {
	Attrs        []xml.Attr `xml:",any,attr"`
	Titles       []xmlText  `xml:"title"`
	Descriptions []xmlText  `xml:"desc"`
	Inner        []byte     `xml:",innerxml"`
}

// parse reads an account's guide. Panels answer 200 with an HTML page when they have no guide, and some publish a
// guide that names channels but holds no programme; both are refused. A fault in the XML ends the guide there, keeping
// what came before it, as players do.
func parse(body io.Reader) (*parsed, error) {
	raw := bufio.NewReader(body)
	var text io.Reader = raw
	// Some panels send the guide compressed without saying so.
	if magic, _ := raw.Peek(2); bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		unpacked, err := gzip.NewReader(raw)
		if err != nil {
			return nil, errNotGuide
		}
		text = unpacked
	}
	decoder := xml.NewDecoder(io.LimitReader(text, maxGuideBytes))
	decoder.Strict = false
	decoder.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		encoding, err := htmlindex.Get(label)
		if err != nil {
			return nil, fmt.Errorf("guide encoding %q: %w", label, err)
		}
		return encoding.NewDecoder().Reader(input), nil
	}
	g := &parsed{channel: map[string]element{}, names: map[string][]string{}, programmes: map[string][]Programme{}}
	inGuide, count := false, 0
	for {
		token, err := decoder.Token()
		if err != nil {
			break
		}
		start, isStart := token.(xml.StartElement)
		switch {
		case !isStart:
			continue
		case !inGuide && start.Name.Local != "tv":
			return nil, errNotGuide
		case !inGuide:
			inGuide = true
			continue
		}
		switch start.Name.Local {
		case "channel":
			var c xmlChannel
			if decoder.DecodeElement(&c, &start) != nil {
				return g.done(count)
			}
			if id := attribute(c.Attrs, "id"); id != "" {
				if _, listed := g.channel[id]; !listed {
					g.channels = append(g.channels, id)
				}
				g.channel[id] = element{c.Attrs, c.Inner}
				for _, name := range c.Names {
					if name := strings.TrimSpace(name.Text); name != "" && !slices.Contains(g.names[id], name) {
						g.names[id] = append(g.names[id], name)
					}
				}
			}
		case "programme":
			var p xmlProgramme
			if decoder.DecodeElement(&p, &start) != nil {
				return g.done(count)
			}
			programme := Programme{
				Channel: attribute(p.Attrs, "channel"),
				Start:   xmltvTime(attribute(p.Attrs, "start")),
				Stop:    xmltvTime(attribute(p.Attrs, "stop")),
				raw:     element{p.Attrs, p.Inner},
			}
			if len(p.Titles) > 0 {
				programme.Title, programme.Language = strings.TrimSpace(p.Titles[0].Text), p.Titles[0].Lang
			}
			if len(p.Descriptions) > 0 {
				programme.Description = strings.TrimSpace(p.Descriptions[0].Text)
			}
			if programme.Channel != "" {
				g.programmes[programme.Channel] = append(g.programmes[programme.Channel], programme)
				count++
			}
		default:
			_ = decoder.Skip()
		}
	}
	if !inGuide {
		return nil, errNotGuide
	}
	return g.done(count)
}

func (g *parsed) done(count int) (*parsed, error) {
	if count == 0 {
		return nil, errNoProgrammes
	}
	return g, nil
}

func attribute(attrs []xml.Attr, name string) string {
	for _, a := range attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// xmltvTime reads "20261214020000 +0000". A time without its offset is taken as UTC.
func xmltvTime(value string) time.Time {
	value = strings.TrimSpace(value)
	for _, layout := range []string{"20060102150405 -0700", "20060102150405"} {
		if t, err := time.Parse(layout, value); err == nil {
			return t
		}
	}
	return time.Time{}
}

// Guide is the guides of every account joined into one.
type Guide struct {
	document   []byte
	programmes map[string][]Programme
	channels   []Channel
}

// Channel is a channel of the guide that has programmes, with the names its guides give it.
type Channel struct {
	ID    string
	Names []string
}

// combine joins the accounts' guides in the order of the accounts. A channel takes its programmes from the first
// guide that has programmes for it, so two accounts listing the same channel never double its programmes.
func combine(guides []*parsed) *Guide {
	g := &Guide{programmes: map[string][]Programme{}}
	var out bytes.Buffer
	out.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<!DOCTYPE tv SYSTEM \"xmltv.dtd\">\n<tv generator-info-name=\"iptv-steady\">\n")
	var order []string
	listed := map[string]bool{}
	for _, p := range guides {
		for _, id := range p.channels {
			if !listed[id] {
				listed[id] = true
				order = append(order, id)
				write(&out, "channel", p.channel[id])
			}
		}
	}
	var unlisted []string
	for _, p := range guides {
		for id := range p.programmes {
			if !listed[id] {
				listed[id] = true
				unlisted = append(unlisted, id)
			}
		}
	}
	slices.Sort(unlisted)
	for _, id := range append(order, unlisted...) {
		for _, p := range guides {
			if programmes := p.programmes[id]; len(programmes) > 0 {
				for _, programme := range programmes {
					write(&out, "programme", programme.raw)
				}
				g.programmes[id] = slices.SortedStableFunc(slices.Values(programmes), func(x, y Programme) int { return x.Start.Compare(y.Start) })
				// The names of the guide whose programmes these are: another guide may give the id to another channel.
				g.channels = append(g.channels, Channel{ID: id, Names: p.names[id]})
				break
			}
		}
	}
	out.WriteString("</tv>\n")
	g.document = out.Bytes()
	return g
}

func write(out *bytes.Buffer, name string, e element) {
	out.WriteString("<" + name)
	for _, a := range e.attrs {
		out.WriteString(" " + a.Name.Local + "=\"")
		_ = xml.EscapeText(out, []byte(a.Value))
		out.WriteString("\"")
	}
	out.WriteString(">")
	out.Write(e.inner)
	out.WriteString("</" + name + ">\n")
}

// Document is the joined guide as XMLTV.
func (g *Guide) Document() []byte { return g.document }

// Channels returns the channels that have programmes, in the order of the guide.
func (g *Guide) Channels() []Channel { return g.channels }

// Has tells whether a channel has programmes.
func (g *Guide) Has(channel string) bool { return len(g.programmes[channel]) > 0 }

// Programmes returns every programme of a channel, by start time.
func (g *Guide) Programmes(channel string) []Programme { return g.programmes[channel] }

// Next returns the programmes of a channel that have not ended at now, at most limit of them when limit is positive.
func (g *Guide) Next(channel string, now time.Time, limit int) []Programme {
	var next []Programme
	for _, programme := range g.programmes[channel] {
		if limit > 0 && len(next) == limit {
			break
		}
		if programme.Stop.After(now) {
			next = append(next, programme)
		}
	}
	return next
}
