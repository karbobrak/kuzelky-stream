package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"kuzelkystream/internal/config"
	"kuzelkystream/internal/google"
)

// ytState is the YouTube API side of the app: the current broadcast (the video viewers watch) and
// what YouTube reports about it. The broadcast id is kept in data\prenos.json, so stopping the stream
// or restarting the app continues the same broadcast at the same address until it is ended.
type ytState struct {
	mu        sync.Mutex
	broadcast *google.Broadcast
	health    google.StreamHealth
	ingest    google.Stream // address + key of the reusable stream
	lastErr   string
	logins    map[string]*google.Login
	activeFor int    // consecutive polls with the stream active while the broadcast is not live
	idleFor   int    // consecutive polls where YouTube gets no video although we stream
	kicked    string // broadcast whose connection was already re-opened because of idleFor
	badTrans  int    // consecutive "invalidTransition" refusals for the current broadcast
	moved     string // broadcast already moved to the other stream because of badTrans
	// op serializes the YouTube operations that change the broadcast (start, switch, the monitor's
	// poll), so the poll never acts on a broadcast that a switch has just ended.
	op         sync.Mutex
	lastIssues string // last logged YouTube remarks
	quota      bool   // the API quota is used up (logged once)
}

type savedBroadcast struct {
	ID    string `json:"id"`
	Title string `json:"nazev"`
}

func (a *App) prenosPath() string { return filepath.Join(a.dir, "data", "prenos.json") }

// loadSavedBroadcast: the broadcast id from the (shared) settings; older versions kept it in
// data\prenos.json.
func (a *App) loadSavedBroadcast() string {
	if id := a.Config().YouTube.BroadcastID; id != "" {
		return id
	}
	var s savedBroadcast
	if b, err := os.ReadFile(a.prenosPath()); err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s.ID
}

func (a *App) saveBroadcast(b *google.Broadcast) { a.saveBroadcastKind(b, "") }

func (a *App) saveBroadcastKind(b *google.Broadcast, kind string) {
	id := ""
	if b != nil {
		id = b.ID
	} else {
		kind = ""
	}
	_ = os.Remove(a.prenosPath()) // migrated into the settings
	y := a.Config().YouTube
	if y.BroadcastID != id || (kind != "" && y.BroadcastKind != kind) || (id == "" && y.BroadcastKind != "") {
		a.updateConfig(func(c *config.Config) {
			c.YouTube.BroadcastID = id
			if kind != "" || id == "" {
				c.YouTube.BroadcastKind = kind
			}
		})
	}
}

// Broadcast kinds.
const (
	KindMatch   = "zapas"
	KindNonstop = "nonstop"
)

// desiredKind: with nonstop broadcasting a match broadcast runs only while a match is open;
// without it every broadcast is a match broadcast (the original behaviour).
func (a *App) desiredKind(cfg config.Config) string {
	if !cfg.YouTube.Nonstop {
		return KindMatch
	}
	a.mt.mu.Lock()
	open := a.mt.cur != nil
	a.mt.mu.Unlock()
	if open {
		return KindMatch
	}
	return KindNonstop
}

func (a *App) broadcastTitle(cfg config.Config, kind string) string {
	if kind == KindNonstop {
		t := cfg.YouTube.NonstopTitle
		if strings.TrimSpace(t) == "" {
			t = cfg.YouTube.ChannelTitle
		}
		if strings.TrimSpace(t) == "" {
			t = "Kuželky – živě"
		}
		return expandTitle(t, time.Now(), a.matchTitleFields())
	}
	t := cfg.YouTube.Title
	a.mt.mu.Lock()
	open := a.mt.cur != nil
	a.mt.mu.Unlock()
	if open && !strings.Contains(t, "{domaci}") && !strings.Contains(t, "{hoste}") && !strings.Contains(t, "{utkani}") {
		// A match broadcast must say who plays (e.g. a title kept from before match broadcasts).
		t = config.DefaultMatchTitle
	}
	return expandTitle(t, time.Now(), a.matchTitleFields())
}

// endOnYouTube completes a broadcast that is live (it becomes a video) and deletes one that never
// went live: left waiting on the stream it would start by itself with the next video, and two
// waiting broadcasts on one stream make YouTube refuse to start either (invalidTransition).
func (a *App) endOnYouTube(ctx context.Context, cl *google.Client, id string) error {
	cur, err := cl.GetBroadcast(ctx, id)
	if err != nil || cur == nil || cur.Ended() {
		return err
	}
	return a.endBroadcast(ctx, cl, *cur)
}

func (a *App) endBroadcast(ctx context.Context, cl *google.Client, b google.Broadcast) error {
	if b.LifeCycle != "live" {
		if err := cl.DeleteBroadcast(ctx, b.ID); err != nil {
			return fmt.Errorf("YouTube: přenos, který nebyl živě, nelze smazat: %w", err)
		}
		a.Log.Printf("YouTube: přenos „%s“ nebyl živě (stav %s) – smazán", b.Title, b.LifeCycle)
		return nil
	}
	if err := cl.Transition(ctx, b.ID, "complete"); err != nil {
		return fmt.Errorf("YouTube: přenos nelze ukončit: %w", err)
	}
	a.Log.Printf("YouTube: přenos „%s“ ukončen (zůstane jako video)", b.Title)
	return nil
}

// cleanupStrays ends or deletes every other not-yet-ended broadcast bound to the app's streams
// (left over from a failed switch or an older version): the stream must feed only keep.
// Errors are only logged – the broadcast itself is ready.
func (a *App) cleanupStrays(ctx context.Context, cl *google.Client, keep string) {
	y := a.Config().YouTube
	ours := func(s string) bool { return s != "" && (s == y.StreamID || s == y.StreamID2) }
	for _, status := range []string{"active", "upcoming"} {
		list, err := cl.ListBroadcasts(ctx, status)
		if err != nil {
			a.Log.Printf("YouTube: seznam přenosů nelze načíst: %v", err)
			return
		}
		for _, b := range list {
			if b.ID == keep || b.Ended() || !ours(b.BoundStream) {
				continue
			}
			a.Log.Printf("YouTube: na streamu visí další přenos „%s“ %s (stav %s) – uklízím ho", b.Title, b.WatchURL(), b.LifeCycle)
			if err := a.endBroadcast(ctx, cl, b); err != nil {
				a.Log.Print(err)
			}
		}
	}
}

func ytClient(y config.YouTube) *google.Client {
	return &google.Client{ClientID: y.ClientID, ClientSecret: y.ClientSecret, RefreshToken: y.RefreshToken}
}

func (a *App) setYTError(err error) {
	a.yt.mu.Lock()
	defer a.yt.mu.Unlock()
	if err == nil {
		a.yt.lastErr = ""
		return
	}
	a.yt.lastErr = err.Error()
}

// expandTitle fills {datum}, {cas} and the match placeholders ({utkani}, {domaci}, …) in the title.
// YouTube allows at most 100 characters.
func expandTitle(t string, now time.Time, fields map[string]string) string {
	pairs := []string{
		"{datum}", fmt.Sprintf("%d. %d. %d", now.Day(), int(now.Month()), now.Year()),
		"{cas}", now.Format("15:04"),
	}
	for k, v := range fields {
		pairs = append(pairs, k, v)
	}
	out := strings.Join(strings.Fields(strings.NewReplacer(pairs...).Replace(t)), " ")
	if r := []rune(out); len(r) > 100 {
		out = string(r[:100])
	}
	return out
}

// prepareYouTube makes sure there is a reusable stream and a broadcast bound to it, and remembers
// the ingest address and key for the encoder. Called before the encoder starts (API mode only).
//
// switching = the encoder is sending while the broadcast changes: a new broadcast then goes over
// the other stream (see config.YouTube.StreamID2), because YouTube will not start it on the stream
// whose broadcast was just ended.
func (a *App) prepareYouTube(ctx context.Context, cfg config.Config, switching bool) error {
	cl := ytClient(cfg.YouTube)
	kind := a.desiredKind(cfg)
	var b *google.Broadcast
	var err error
	if id := a.loadSavedBroadcast(); id != "" {
		if b, err = cl.GetBroadcast(ctx, id); err != nil {
			return fmt.Errorf("YouTube přenos: %w", err)
		}
		if b != nil && b.Ended() {
			b = nil
		}
		savedKind := cfg.YouTube.BroadcastKind
		if savedKind == "" {
			savedKind = KindMatch
		}
		if b != nil && savedKind != kind {
			// Match ↔ alley: end the current broadcast (a video), the stream itself goes on.
			if err := a.endOnYouTube(ctx, cl, b.ID); err != nil {
				return err
			}
			b = nil
		}
	}
	created := b == nil
	if created {
		nb, err := cl.CreateBroadcast(ctx, a.broadcastTitle(cfg, kind), cfg.YouTube.Privacy)
		if err != nil {
			return fmt.Errorf("YouTube: nelze založit přenos: %w", err)
		}
		b = &nb
		a.Log.Printf("YouTube: založen přenos „%s“ %s (monitor %v, autostart %v)", b.Title, b.WatchURL(), b.MonitorStream, b.AutoStart)
	} else {
		a.Log.Printf("YouTube: pokračuji v přenosu „%s“ %s (stav %s)", b.Title, b.WatchURL(), b.LifeCycle)
	}
	st, err := a.pickStream(ctx, cl, switching && created)
	if err != nil {
		return err
	}
	// Binding is idempotent; doing it every time also repairs a broadcast unbound in Studio.
	if err := cl.Bind(ctx, b.ID, st.ID); err != nil {
		return fmt.Errorf("YouTube: nelze propojit přenos se streamem: %w", err)
	}
	a.saveBroadcastKind(b, kind)
	a.yt.mu.Lock()
	a.yt.broadcast, a.yt.ingest, a.yt.lastErr, a.yt.activeFor, a.yt.badTrans = b, st, "", 0, 0
	a.yt.mu.Unlock()
	a.cleanupStrays(ctx, cl, b.ID)
	return nil
}

// pickStream returns the stream to send to: the current one, or with other the second one, which
// then becomes the current one (created on first use).
func (a *App) pickStream(ctx context.Context, cl *google.Client, other bool) (google.Stream, error) {
	y := a.Config().YouTube
	id := y.StreamID
	if other {
		id = y.StreamID2
		if id == y.StreamID {
			id = ""
		}
	}
	st, err := cl.EnsureStream(ctx, id)
	if err != nil {
		return google.Stream{}, fmt.Errorf("YouTube stream: %w", err)
	}
	switch {
	case other:
		if st.ID != id {
			a.Log.Printf("YouTube: založen druhý stream %s", st.ID)
		}
		a.Log.Printf("YouTube: nový přenos poběží přes stream %s (na předchozím doznívá ukončený přenos)", st.ID)
		a.updateYouTubeConfig(func(c *config.YouTube) { c.StreamID, c.StreamID2 = st.ID, y.StreamID })
	case st.ID != y.StreamID:
		a.Log.Printf("YouTube: založen nový stream %s", st.ID)
		a.updateYouTubeConfig(func(c *config.YouTube) { c.StreamID = st.ID })
	}
	return st, nil
}

// reconnect sends the encoder to the current stream (address and key may have changed).
func (a *App) reconnect(msg string) {
	if e := a.engine(); e != nil {
		a.Log.Print(msg)
		e.SetConfig(a.runtime(a.Config()))
		e.RestartOutput()
	}
}

// moveToOtherStream binds a broadcast that YouTube refuses to start to the other stream and
// reconnects the encoder there (call with a.yt.op held).
func (a *App) moveToOtherStream(ctx context.Context, cl *google.Client, b *google.Broadcast) error {
	st, err := a.pickStream(ctx, cl, true)
	if err != nil {
		return err
	}
	if err := cl.Bind(ctx, b.ID, st.ID); err != nil {
		return fmt.Errorf("YouTube: nelze propojit přenos se streamem: %w", err)
	}
	a.yt.mu.Lock()
	a.yt.ingest, a.yt.activeFor, a.yt.badTrans = st, 0, 0
	a.yt.mu.Unlock()
	a.reconnect("YouTube: navazuji spojení na druhý stream")
	return nil
}

// Poll intervals. Every poll costs 2 units of the YouTube API daily quota (10 000): polling every
// 15 s around the clock (nonstop broadcast) used 11 520 units a day and ran out of quota, after
// which no broadcast could be switched or ended. A live, healthy broadcast is polled once a minute
// (2 880 units a day), leaving plenty for switching broadcasts (about 200 units each).
const (
	pollFast  = 15 * time.Second // broadcast not live yet, no video, or a problem: react quickly
	pollLive  = 60 * time.Second // live and YouTube receives video
	pollQuota = 15 * time.Minute // quota used up: wait for it to reset
)

// monitorYouTube polls the broadcast and stream health while streaming in API mode.
func (a *App) monitorYouTube(ctx context.Context) {
	wait := pollFast
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if a.Config().YouTube.Mode != "api" {
			return
		}
		wait = a.pollYouTube(ctx)
	}
}

// pollYouTube checks the broadcast once and returns how long to wait before the next check.
func (a *App) pollYouTube(ctx context.Context) time.Duration {
	// Not while a switch runs: the broadcast it ends would look "ended outside the app".
	a.yt.op.Lock()
	defer a.yt.op.Unlock()
	if ctx.Err() != nil {
		return pollFast
	}
	cfg := a.Config()
	cl := ytClient(cfg.YouTube)
	a.yt.mu.Lock()
	cur := a.yt.broadcast
	a.yt.mu.Unlock()
	if cur == nil {
		return pollFast
	}
	failed := func(err error) time.Duration {
		a.setYTError(err)
		if google.IsQuotaExceeded(err) {
			a.yt.mu.Lock()
			first := !a.yt.quota
			a.yt.quota = true
			a.yt.mu.Unlock()
			if first {
				a.Log.Print("YouTube: vyčerpaný denní limit API – kontrola přenosu se zpomalí, vysílání běží dál")
			}
			return pollQuota
		}
		return pollFast
	}
	h, err := cl.StreamHealth(ctx, cfg.YouTube.StreamID)
	if err != nil {
		return failed(err)
	}
	b, err := cl.GetBroadcast(ctx, cur.ID)
	if err != nil {
		return failed(err)
	}
	a.yt.mu.Lock()
	if a.yt.quota {
		a.yt.quota = false
		a.Log.Print("YouTube: limit API je zase k dispozici")
	}
	a.yt.mu.Unlock()

	if b == nil || b.Ended() {
		// Ended or deleted outside the app (YouTube Studio). Keep viewers served: start a new one.
		a.Log.Print("YouTube: přenos byl ukončen mimo aplikaci – zakládám nový (bude mít novou adresu)")
		if err := a.switchLocked(ctx); err != nil {
			a.setYTError(err)
		}
		return pollFast
	}

	a.yt.mu.Lock()
	a.yt.broadcast, a.yt.health, a.yt.lastErr = b, h, ""
	needLive := b.LifeCycle != "live" && h.Status == "active"
	if needLive {
		a.yt.activeFor++
	} else {
		a.yt.activeFor = 0
	}
	activeFor := a.yt.activeFor
	// We stream, the broadcast waits, but YouTube reports no incoming video: re-open the connection
	// once per broadcast after about a minute (YouTube sometimes ignores an open connection).
	waiting := (b.LifeCycle == "ready" || b.LifeCycle == "created") && h.Status != "active"
	if waiting && a.Running() {
		a.yt.idleFor++
	} else {
		a.yt.idleFor = 0
	}
	kick := a.yt.idleFor >= 4 && a.yt.kicked != b.ID
	if kick {
		a.yt.kicked, a.yt.idleFor = b.ID, 0
	}
	a.yt.mu.Unlock()
	if kick {
		if e := a.engine(); e != nil {
			a.Log.Printf("YouTube: přenos „%s“ čeká a nepřijímá video – znovu navazuji spojení", b.Title)
			e.RestartOutput()
		}
	}

	// Auto-start normally switches the broadcast to live by itself. If YouTube receives video for
	// ~45 s and still has not done it (the "Preparing stream" hang), switch it explicitly.
	// With the monitor stream on, YouTube only allows ready → testing → live.
	if needLive && activeFor >= 3 && (b.LifeCycle == "ready" || b.LifeCycle == "testing") {
		next := "live"
		if b.LifeCycle == "ready" && b.MonitorStream {
			next = "testing"
		}
		a.Log.Printf("YouTube: přenos je ve stavu %s (monitor %v, autostart %v), přestože data chodí – přepínám na %s",
			b.LifeCycle, b.MonitorStream, b.AutoStart, next)
		err := cl.Transition(ctx, b.ID, next)
		if err != nil && next == "live" && b.LifeCycle == "ready" && google.IsInvalidTransition(err) {
			// Some broadcasts insist on the testing step even with the monitor reported off.
			a.Log.Print("YouTube: přímý přechod na živé odmítnut – zkouším přes testovací stav")
			err = cl.Transition(ctx, b.ID, "testing")
		}
		if err != nil {
			a.Log.Printf("YouTube: přepnutí selhalo: %v", err)
			a.setYTError(err)
		}
		// Refused again and again although video flows: YouTube ties this stream to an ended
		// broadcast. Move the broadcast to the other stream (once per broadcast).
		a.yt.mu.Lock()
		if google.IsInvalidTransition(err) {
			a.yt.badTrans++
		} else {
			a.yt.badTrans = 0
		}
		move := a.yt.badTrans >= 2 && a.yt.moved != b.ID
		if move {
			a.yt.moved = b.ID
		}
		a.yt.mu.Unlock()
		if move {
			a.Log.Printf("YouTube: přenos „%s“ nejde na tomto streamu spustit – přesouvám ho na druhý stream", b.Title)
			if err := a.moveToOtherStream(ctx, cl, b); err != nil {
				a.Log.Printf("YouTube: přesun na druhý stream selhal: %v", err)
				a.setYTError(err)
			}
		}
	}
	// Log YouTube's remarks only when they change (they repeat on every poll).
	key := strings.Join(h.Issues, "\n")
	a.yt.mu.Lock()
	changed := key != a.yt.lastIssues
	a.yt.lastIssues = key
	a.yt.mu.Unlock()
	if changed {
		for _, issue := range h.Issues {
			a.Log.Printf("YouTube hlásí: %s", issue)
		}
	}
	if b.LifeCycle == "live" && h.Status == "active" {
		return pollLive
	}
	return pollFast
}

// StartMatchBroadcast starts broadcasting the open match: starts streaming, or – when the alley
// is already being broadcast nonstop – ends that broadcast and switches to a new one for the match
// (own link and video). The stream to YouTube itself is not interrupted.
func (a *App) StartMatchBroadcast(ctx context.Context) error {
	if !a.Running() {
		return a.Start()
	}
	a.yt.op.Lock()
	defer a.yt.op.Unlock()
	cfg := a.Config()
	if cfg.YouTube.Mode != "api" || cfg.Output.Target != "youtube" {
		return nil
	}
	if cfg.YouTube.BroadcastKind == KindMatch && a.desiredKind(cfg) == KindMatch {
		return nil // already the match broadcast
	}
	return a.switchLocked(ctx)
}

// switchLocked ends the current broadcast and binds a new one while streaming (call with a.yt.op
// held). YouTube does not start a new broadcast on the stream whose broadcast was just ended, so
// the new one goes over the other stream and the encoder reconnects there (a few seconds' gap).
func (a *App) switchLocked(ctx context.Context) error {
	if err := a.prepareYouTube(ctx, a.Config(), a.Running()); err != nil {
		return err
	}
	a.reconnect("YouTube: nový přenos – navazuji spojení na jeho stream")
	return nil
}

// EndMatchBroadcast ends the match: its broadcast becomes a video, the score disappears and,
// with nonstop broadcasting, the alley goes on as a new broadcast. Without nonstop the streaming
// stops (as EndBroadcast).
func (a *App) EndMatchBroadcast(ctx context.Context) error {
	cfg := a.Config()
	a.CloseMatch()
	if !cfg.YouTube.Nonstop || cfg.YouTube.Mode != "api" || cfg.Output.Target != "youtube" {
		return a.EndBroadcast(ctx)
	}
	if a.Running() {
		a.yt.op.Lock()
		defer a.yt.op.Unlock()
		return a.switchLocked(ctx) // ends the match broadcast, starts the alley one
	}
	// Not streaming: just end the match broadcast; the next start is the alley.
	if id := a.loadSavedBroadcast(); id != "" && cfg.YouTube.APIReady() {
		if err := a.endOnYouTube(ctx, ytClient(cfg.YouTube), id); err != nil {
			return err
		}
	}
	a.saveBroadcast(nil)
	return nil
}

// AutoStart begins broadcasting when the app starts, if nonstop broadcasting is on and ready.
// Right after the computer starts the network may not be up yet, so a failed start is tried again
// (15 s, 30 s, 1 min, then every 2 min) for half an hour.
func (a *App) AutoStart() {
	delay := 15 * time.Second
	deadline := time.Now().Add(30 * time.Minute)
	for try := 1; ; try++ {
		cfg := a.Config()
		if !cfg.YouTube.Nonstop || cfg.YouTube.Mode != "api" || !cfg.YouTube.APIReady() || cfg.Output.Target != "youtube" || a.Running() {
			return
		}
		if try == 1 {
			a.Log.Print("nonstop vysílání: spouštím automaticky")
		} else {
			a.Log.Printf("nonstop vysílání: %d. pokus o spuštění", try)
		}
		err := a.Start()
		if err == nil {
			return
		}
		if time.Now().Add(delay).After(deadline) {
			a.Log.Printf("nonstop vysílání se nespustilo: %v – vzdávám, spusťte ho ručně", err)
			return
		}
		a.Log.Printf("nonstop vysílání se nespustilo: %v – zkusím znovu za %v", err, delay)
		time.Sleep(delay)
		delay = min(2*delay, 2*time.Minute)
	}
}

// EndBroadcast stops the stream and ends the broadcast on YouTube (the video becomes a recording).
// The next start creates a new broadcast with a new address.
func (a *App) EndBroadcast(ctx context.Context) error {
	a.Stop()
	cfg := a.Config()
	a.yt.mu.Lock()
	b := a.yt.broadcast
	a.yt.broadcast, a.yt.health = nil, google.StreamHealth{}
	a.yt.mu.Unlock()
	if b == nil {
		if id := a.loadSavedBroadcast(); id != "" {
			b = &google.Broadcast{ID: id}
		}
	}
	a.saveBroadcast(nil)
	if b == nil || cfg.YouTube.Mode != "api" || !cfg.YouTube.APIReady() {
		return nil
	}
	cl := ytClient(cfg.YouTube)
	cur, err := cl.GetBroadcast(ctx, b.ID)
	if err != nil {
		return err
	}
	if cur == nil || cur.Ended() {
		return nil
	}
	return a.endBroadcast(ctx, cl, *cur)
}

// ---------------------------------------------------------------- sign-in

// Sign-in kinds: Google refuses YouTube and Drive scopes in one request.
const (
	LoginYouTube = "youtube"
	LoginDrive   = "disk"
)

// BeginLogin returns the Google consent URL; redirect is this app's /oauth2/callback URL.
func (a *App) BeginLogin(redirect, kind string) (string, error) {
	cfg := a.Config()
	if cfg.YouTube.ClientID == "" || cfg.YouTube.ClientSecret == "" {
		return "", errors.New("nejdřív vyplňte a uložte Client ID a Client secret (Nastavení → YouTube → Přístup k API)")
	}
	scope := google.ScopeYouTube
	if kind == LoginDrive {
		scope = google.ScopeDriveFile
	}
	l := google.NewLogin(redirect, scope)
	a.yt.mu.Lock()
	if a.yt.logins == nil {
		a.yt.logins = map[string]*google.Login{}
	}
	for k, v := range a.yt.logins {
		if time.Since(v.Created) > 15*time.Minute {
			delete(a.yt.logins, k)
		}
	}
	a.yt.logins[l.State] = l
	a.yt.mu.Unlock()
	return l.AuthURL(cfg.YouTube.ClientID), nil
}

// FinishLogin handles the redirect back from Google and stores the sign-in in config.json.
func (a *App) FinishLogin(ctx context.Context, state, code string) (string, error) {
	a.yt.mu.Lock()
	l := a.yt.logins[state]
	delete(a.yt.logins, state)
	a.yt.mu.Unlock()
	if l == nil {
		return "", errors.New("neplatné nebo prošlé přihlášení – zkuste to znovu z Nastavení")
	}
	cfg := a.Config()
	refresh, scopes, err := l.Exchange(ctx, cfg.YouTube.ClientID, cfg.YouTube.ClientSecret, code)
	if err != nil {
		return "", err
	}
	if !google.HasScope(scopes, l.Scope) {
		return "", errors.New("při přihlášení nebyl povolen požadovaný přístup – zkuste to znovu a nechte oprávnění zaškrtnuté")
	}
	if l.Scope == google.ScopeDriveFile {
		cl := &google.Client{ClientID: cfg.YouTube.ClientID, ClientSecret: cfg.YouTube.ClientSecret, RefreshToken: refresh}
		acct, err := cl.DriveAccount(ctx)
		if err != nil {
			return "", fmt.Errorf("%w (je v Google Cloud zapnuté Google Drive API?)", err)
		}
		a.updateConfig(func(c *config.Config) {
			if c.Cloud.Account != acct {
				c.Cloud.FolderID, c.Cloud.SheetID = "", "" // another account: its own folder and spreadsheet
			}
			c.Cloud.RefreshToken, c.Cloud.Account, c.Cloud.Scopes = refresh, acct, scopes
		})
		a.Log.Printf("Google Disk: přihlášen účet %s", acct)
		a.cloudReconcile()
		return "Google Disk – " + acct, nil
	}

	y := cfg.YouTube
	y.RefreshToken = refresh
	ch, err := ytClient(y).MyChannel(ctx)
	if err != nil {
		return "", err
	}
	a.updateConfig(func(c *config.Config) {
		if c.YouTube.ChannelID != ch.ID {
			c.YouTube.StreamID, c.YouTube.StreamID2 = "", "" // a different channel needs its own streams
		}
		c.YouTube.RefreshToken, c.YouTube.ChannelID, c.YouTube.ChannelTitle = refresh, ch.ID, ch.Title
	})
	a.Log.Printf("YouTube: přihlášen kanál „%s“", ch.Title)
	return "YouTube – " + ch.Title, nil
}

// LogoutDrive forgets the Google Drive sign-in (backup and spreadsheet stop).
func (a *App) LogoutDrive() {
	a.updateConfig(func(c *config.Config) {
		c.Cloud.RefreshToken, c.Cloud.Account, c.Cloud.Scopes = "", "", ""
	})
	a.Log.Print("Google Disk: odhlášeno")
}

func (a *App) Logout() {
	a.updateConfig(func(c *config.Config) {
		c.YouTube.RefreshToken, c.YouTube.ChannelID, c.YouTube.ChannelTitle, c.YouTube.StreamID = "", "", "", ""
		c.YouTube.StreamID2 = ""
	})
	a.saveBroadcast(nil)
	a.yt.mu.Lock()
	a.yt.broadcast = nil
	a.yt.mu.Unlock()
	a.Log.Print("YouTube: odhlášeno")
}

// updateYouTubeConfig changes app-managed YouTube fields and saves config.json.
func (a *App) updateYouTubeConfig(f func(*config.YouTube)) {
	a.updateConfig(func(c *config.Config) { f(&c.YouTube) })
}

// updateConfig changes app-managed settings and saves config.json.
func (a *App) updateConfig(f func(*config.Config)) {
	a.mu.Lock()
	old := a.cfg
	f(&a.cfg)
	a.stampShared(old, &a.cfg)
	c := a.cfg
	a.mu.Unlock()
	if err := config.Save(a.cfgPath, c); err != nil {
		a.Log.Printf("nelze uložit %s: %v", a.cfgPath, err)
	}
	a.sharedChanged(old, c)
}

// ---------------------------------------------------------------- status

type YTStatus struct {
	Mode        string   `json:"rezim"`
	SignedIn    bool     `json:"prihlaseno"`
	Channel     string   `json:"kanal,omitempty"`
	ChannelLive string   `json:"kanalLive,omitempty"`
	Title       string   `json:"nazev,omitempty"`
	WatchURL    string   `json:"odkaz,omitempty"`
	LifeCycle   string   `json:"stavPrenosu,omitempty"`
	Privacy     string   `json:"soukromi,omitempty"`
	StreamState string   `json:"stavStreamu,omitempty"`
	Health      string   `json:"zdravi,omitempty"`
	Issues      []string `json:"problemy,omitempty"`
	Error       string   `json:"chyba,omitempty"`
	Kind        string   `json:"druh,omitempty"` // zapas | nonstop
	Nonstop     bool     `json:"nonstop"`
}

func (a *App) ytStatus() YTStatus {
	cfg := a.Config()
	s := YTStatus{Mode: cfg.YouTube.Mode, SignedIn: cfg.YouTube.APIReady(), Channel: cfg.YouTube.ChannelTitle,
		Kind: cfg.YouTube.BroadcastKind, Nonstop: cfg.YouTube.Nonstop}
	if cfg.YouTube.ChannelID != "" {
		s.ChannelLive = "https://www.youtube.com/channel/" + cfg.YouTube.ChannelID + "/live"
	}
	a.yt.mu.Lock()
	defer a.yt.mu.Unlock()
	if b := a.yt.broadcast; b != nil {
		s.Title, s.WatchURL, s.LifeCycle, s.Privacy = b.Title, b.WatchURL(), b.LifeCycle, b.Privacy
	} else if cfg.YouTube.Mode == "api" {
		// Not streaming now, but a broadcast from earlier continues on the next start.
		if id := cfg.YouTube.BroadcastID; id != "" {
			s.WatchURL = (google.Broadcast{ID: id}).WatchURL()
		}
	}
	s.StreamState, s.Health, s.Issues, s.Error = a.yt.health.Status, a.yt.health.Health, a.yt.health.Issues, a.yt.lastErr
	return s
}
