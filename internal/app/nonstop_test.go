package app

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"kuzelkystream/internal/config"
	"kuzelkystream/internal/google"
	"kuzelkystream/internal/match"
)

// fakeYouTube: reusable streams and broadcasts that go live as soon as they are bound (as with
// auto-start while video is flowing) – except on a stream whose broadcast was ended while the
// encoder kept sending ("tainted"), as the real YouTube does.
type fakeYouTube struct {
	mu         sync.Mutex
	broadcasts map[string]*fakeBroadcast
	order      []string
	streams    map[string]bool // id → tainted
	sending    bool            // the encoder keeps the connection open across a switch
}

type fakeBroadcast struct {
	Title, State, Stream string
}

func (f *fakeYouTube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	p, q := strings.TrimPrefix(r.URL.Path, "/youtube/v3/"), r.URL.Query()
	switch {
	case r.URL.Path == "/token":
		io.WriteString(w, `{"access_token":"A","expires_in":3600}`)
	case p == "liveStreams" && r.Method == "POST":
		id := fmt.Sprintf("S%d", len(f.streams)+1)
		f.streams[id] = false
		fmt.Fprintf(w, `{"id":%q,"cdn":{"ingestionInfo":{"streamName":"key-%s","ingestionAddress":"rtmp://x"}}}`, id, id)
	case p == "liveStreams":
		id := q.Get("id")
		if _, ok := f.streams[id]; !ok {
			io.WriteString(w, `{"items":[]}`)
			return
		}
		fmt.Fprintf(w, `{"items":[{"id":%q,"cdn":{"ingestionInfo":{"streamName":"key-%s","ingestionAddress":"rtmp://x"}},"status":{"streamStatus":"active"}}]}`, id, id)
	case p == "liveBroadcasts" && r.Method == "POST":
		var body struct {
			Snippet struct{ Title string } `json:"snippet"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		id := fmt.Sprintf("B%d", len(f.order)+1)
		f.broadcasts[id] = &fakeBroadcast{Title: body.Snippet.Title, State: "ready"}
		f.order = append(f.order, id)
		fmt.Fprintf(w, `{"id":%q,"snippet":{"title":%q},"status":{"lifeCycleStatus":"ready"}}`, id, body.Snippet.Title)
	case p == "liveBroadcasts" && r.Method == "DELETE":
		delete(f.broadcasts, q.Get("id"))
		w.WriteHeader(http.StatusNoContent)
	case p == "liveBroadcasts" && q.Get("broadcastStatus") != "":
		want := map[string]bool{"live": q.Get("broadcastStatus") == "active", "testing": q.Get("broadcastStatus") == "active",
			"ready": q.Get("broadcastStatus") == "upcoming", "created": q.Get("broadcastStatus") == "upcoming"}
		var items []string
		for _, id := range f.order {
			if b := f.broadcasts[id]; b != nil && want[b.State] {
				items = append(items, fmt.Sprintf(`{"id":%q,"snippet":{"title":%q},"status":{"lifeCycleStatus":%q},"contentDetails":{"boundStreamId":%q}}`, id, b.Title, b.State, b.Stream))
			}
		}
		fmt.Fprintf(w, `{"items":[%s]}`, strings.Join(items, ","))
	case p == "liveBroadcasts":
		b := f.broadcasts[q.Get("id")]
		if b == nil {
			io.WriteString(w, `{"items":[]}`)
			return
		}
		fmt.Fprintf(w, `{"items":[{"id":%q,"snippet":{"title":%q},"status":{"lifeCycleStatus":%q},"contentDetails":{"boundStreamId":%q}}]}`, q.Get("id"), b.Title, b.State, b.Stream)
	case p == "liveBroadcasts/bind":
		b := f.broadcasts[q.Get("id")]
		b.Stream = q.Get("streamId")
		if !f.streams[b.Stream] {
			b.State = "live"
		}
		io.WriteString(w, `{}`)
	case p == "liveBroadcasts/transition":
		b := f.broadcasts[q.Get("id")]
		if q.Get("broadcastStatus") == "complete" && f.sending {
			f.streams[b.Stream] = true
		}
		b.State = q.Get("broadcastStatus")
		io.WriteString(w, `{}`)
	default:
		w.WriteHeader(404)
	}
}

func (f *fakeYouTube) state(id string) (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.broadcasts[id]
	if b == nil {
		return "", "deleted"
	}
	return b.Title, b.State
}

// Alley (nonstop) → match → alley: every switch ends the previous broadcast (a video) and binds a
// new one to the same stream; the match broadcast is titled after the match.
func TestNonstopSwitching(t *testing.T) {
	fy := &fakeYouTube{broadcasts: map[string]*fakeBroadcast{}, streams: map[string]bool{"S1": false}}
	srv := httptest.NewServer(fy)
	defer srv.Close()
	google.SetBaseURLForTest(srv.URL)

	dir := t.TempDir()
	cfg := config.Default()
	cfg.YouTube.ClientID, cfg.YouTube.ClientSecret, cfg.YouTube.RefreshToken = "id", "secret", "YT"
	cfg.YouTube.StreamID = "S1"
	a := New(dir, filepath.Join(dir, "config.json"), cfg, "ffmpeg", log.New(io.Discard, "", 0), NewLogBuf(10))
	ctx := t.Context()

	// No match open: the alley.
	if err := a.prepareYouTube(ctx, a.Config(), false); err != nil {
		t.Fatal(err)
	}
	if c := a.Config().YouTube; c.BroadcastID != "B1" || c.BroadcastKind != KindNonstop {
		t.Fatalf("alley broadcast: %q %q", c.BroadcastID, c.BroadcastKind)
	}
	if title, _ := fy.state("B1"); title != "TJ Sparta Kutná Hora" {
		t.Fatalf("alley title %q", title)
	}

	// A match: the alley broadcast ends, the match gets its own.
	m := match.New(cfg.Rules)
	m.Home.Name, m.Away.Name = "TJ Sparta Kutná Hora", "TJ Lhotka"
	if err := a.NewMatch(m); err != nil {
		t.Fatal(err)
	}
	if err := a.prepareYouTube(ctx, a.Config(), false); err != nil {
		t.Fatal(err)
	}
	if _, st := fy.state("B1"); st != "complete" {
		t.Fatalf("alley broadcast state %q after the match started", st)
	}
	c := a.Config().YouTube
	title, st := fy.state(c.BroadcastID)
	if c.BroadcastID != "B2" || c.BroadcastKind != KindMatch || st != "live" || !strings.HasPrefix(title, "TJ Sparta Kutná Hora – TJ Lhotka (") {
		t.Fatalf("match broadcast %q %q %q %q", c.BroadcastID, c.BroadcastKind, title, st)
	}
	// Starting the match again changes nothing.
	a.mt.mu.Lock()
	open := a.mt.cur != nil
	a.mt.mu.Unlock()
	if !open {
		t.Fatal("match not open")
	}

	// End of the match (not streaming in this test): the match broadcast ends, the score is gone.
	if err := a.EndMatchBroadcast(ctx); err != nil {
		t.Fatal(err)
	}
	if _, st := fy.state("B2"); st != "complete" {
		t.Fatalf("match broadcast state %q after the end", st)
	}
	if a.MatchView().Match != nil {
		t.Fatal("match still open after its end")
	}
	// The next start is the alley again.
	if err := a.prepareYouTube(ctx, a.Config(), false); err != nil {
		t.Fatal(err)
	}
	if c := a.Config().YouTube; c.BroadcastID != "B3" || c.BroadcastKind != KindNonstop {
		t.Fatalf("after the match: %q %q", c.BroadcastID, c.BroadcastKind)
	}
}

// A match started while the alley is on air: the match broadcast goes over the second stream
// (the first one still carries the ended alley broadcast) and goes live; the next switch goes back
// to the first stream. A title without team fields still names the teams.
func TestSwitchUsesOtherStream(t *testing.T) {
	fy := &fakeYouTube{broadcasts: map[string]*fakeBroadcast{}, streams: map[string]bool{"S1": false}, sending: true}
	srv := httptest.NewServer(fy)
	defer srv.Close()
	google.SetBaseURLForTest(srv.URL)

	dir := t.TempDir()
	cfg := config.Default()
	cfg.YouTube.ClientID, cfg.YouTube.ClientSecret, cfg.YouTube.RefreshToken = "id", "secret", "YT"
	cfg.YouTube.StreamID, cfg.YouTube.Nonstop = "S1", true
	cfg.YouTube.Title = "Kuželky – přímý přenos {datum}"
	a := New(dir, filepath.Join(dir, "config.json"), cfg, "ffmpeg", log.New(io.Discard, "", 0), NewLogBuf(10))
	ctx := t.Context()

	if err := a.prepareYouTube(ctx, a.Config(), false); err != nil {
		t.Fatal(err)
	}
	m := match.New(cfg.Rules)
	m.Home.Name, m.Away.Name = "KK Kolín", "SKK Přelouč"
	if err := a.NewMatch(m); err != nil {
		t.Fatal(err)
	}
	if err := a.prepareYouTube(ctx, a.Config(), true); err != nil {
		t.Fatal(err)
	}
	y := a.Config().YouTube
	title, st := fy.state(y.BroadcastID)
	if y.StreamID != "S2" || y.StreamID2 != "S1" || st != "live" {
		t.Fatalf("match broadcast: streams %q/%q, state %q", y.StreamID, y.StreamID2, st)
	}
	if !strings.HasPrefix(title, "KK Kolín – SKK Přelouč (") {
		t.Fatalf("match title %q", title)
	}
	if k := a.runtime(a.Config()).YouTube.Key; k != "key-S2" {
		t.Fatalf("encoder key %q, want the second stream's", k)
	}

	// End of the match while streaming: the alley goes back over S1, which is idle by now.
	fy.mu.Lock()
	fy.streams["S1"] = false
	fy.mu.Unlock()
	a.CloseMatch()
	if err := a.prepareYouTube(ctx, a.Config(), true); err != nil {
		t.Fatal(err)
	}
	y = a.Config().YouTube
	if _, st := fy.state(y.BroadcastID); y.StreamID != "S1" || y.StreamID2 != "S2" || st != "live" {
		t.Fatalf("alley again: streams %q/%q, state %q", y.StreamID, y.StreamID2, st)
	}
}

// Broadcasts left waiting on the app's stream (a failed switch in 1.8.0 left several) are cleaned
// up when a broadcast is set up: never-live ones deleted, a live one completed. A broadcast on
// another stream (made in Studio) is left alone.
func TestCleanupStrays(t *testing.T) {
	fy := &fakeYouTube{broadcasts: map[string]*fakeBroadcast{}, streams: map[string]bool{"S1": false, "SX": false}}
	fy.broadcasts["OLD1"] = &fakeBroadcast{Title: "zbytek 1", State: "ready", Stream: "S1"}
	fy.broadcasts["OLD2"] = &fakeBroadcast{Title: "zbytek 2", State: "live", Stream: "S1"}
	fy.broadcasts["OTHER"] = &fakeBroadcast{Title: "ze Studia", State: "ready", Stream: "SX"}
	fy.order = []string{"OLD1", "OLD2", "OTHER"}
	srv := httptest.NewServer(fy)
	defer srv.Close()
	google.SetBaseURLForTest(srv.URL)

	dir := t.TempDir()
	cfg := config.Default()
	cfg.YouTube.ClientID, cfg.YouTube.ClientSecret, cfg.YouTube.RefreshToken = "id", "secret", "YT"
	cfg.YouTube.StreamID = "S1"
	a := New(dir, filepath.Join(dir, "config.json"), cfg, "ffmpeg", log.New(io.Discard, "", 0), NewLogBuf(10))
	if err := a.prepareYouTube(t.Context(), a.Config(), false); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"OLD1": "deleted", "OLD2": "complete", "OTHER": "ready"} {
		if _, st := fy.state(id); st != want {
			t.Errorf("%s: %q, want %q", id, st, want)
		}
	}
	if _, st := fy.state(a.Config().YouTube.BroadcastID); st != "live" {
		t.Errorf("new broadcast %q", st)
	}
}
