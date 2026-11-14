package httpapi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"iptv-steady/internal/accounts"
)

// guideProbeLimit bounds what is held while judging a guide. Channels come before programmes, so a
// guide naming more channels than fit here is served without looking further.
const guideProbeLimit = 8 << 20

var (
	errNotGuide     = errors.New("answer is not an XMLTV guide")
	errNoProgrammes = errors.New("guide holds no programme")
)

func (s *Server) handleGuide(w http.ResponseWriter, r *http.Request) {
	if s.authenticate(r.FormValue("username"), r.FormValue("password")) == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	for _, account := range s.pool.All() {
		head, rest, err := s.openGuide(r, account)
		if err != nil {
			slog.Warn("guide skipped", "error", account.Client.Sanitize(err))
			continue
		}
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		_, _ = w.Write(head)
		_, _ = io.Copy(w, rest)
		rest.Close()
		return
	}
	http.Error(w, "guide unavailable", http.StatusBadGateway)
}

// openGuide asks an account for its guide and, when it holds one, returns the part read to judge it
// followed by the rest of the answer, still unread.
func (s *Server) openGuide(r *http.Request, account *accounts.Account) ([]byte, io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, account.Client.GuideURL(), nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("User-Agent", s.pool.UserAgent())
	response, err := s.pool.APIClient().Do(request)
	if err != nil {
		return nil, nil, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, nil, fmt.Errorf("guide: HTTP %d", response.StatusCode)
	}
	head, err := probeGuide(response.Body)
	if err != nil {
		response.Body.Close()
		return nil, nil, fmt.Errorf("%w (%s)", err, response.Header.Get("Content-Type"))
	}
	return head, response.Body, nil
}

// probeGuide reads the start of an answer and returns those bytes once they show a guide worth
// serving. A panel whose guide is missing still answers 200, with an HTML page (XC_VM says
// EPG_FILE_MISSING), and some panels publish a guide that names channels but holds no programme.
// Passing either on would leave the player without a guide while another account has one.
func probeGuide(body io.Reader) ([]byte, error) {
	var seen bytes.Buffer
	raw := bufio.NewReader(io.TeeReader(io.LimitReader(body, guideProbeLimit), &seen))
	var text io.Reader = raw
	// Some panels send the guide compressed without saying so; it is passed on as it came.
	if magic, _ := raw.Peek(2); bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		unpacked, err := gzip.NewReader(raw)
		if err != nil {
			return nil, errNotGuide
		}
		text = unpacked
	}
	decoder := xml.NewDecoder(text)
	decoder.Strict = false
	// Only element names are read, and they are ASCII whatever encoding the guide declares.
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	inGuide := false
	for {
		token, err := decoder.Token()
		switch {
		case err == io.EOF && inGuide && seen.Len() < guideProbeLimit:
			return nil, errNoProgrammes
		case err != nil && inGuide:
			// Too many channels to keep looking, or a fault in the XML that players read past.
			return seen.Bytes(), nil
		case err != nil:
			return nil, errNotGuide
		}
		start, isStart := token.(xml.StartElement)
		switch {
		case !isStart:
		case !inGuide && start.Name.Local != "tv":
			return nil, errNotGuide
		case !inGuide:
			inGuide = true
		case start.Name.Local == "programme":
			return seen.Bytes(), nil
		}
	}
}
