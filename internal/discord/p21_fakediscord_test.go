package discord

// Phase 2.1: a stand-in Discord that is reached over real HTTP (loopback only) by a real
// *discordgo.Session, so that the request the feed serializes and the reply it decodes are the
// real ones. It keeps its own record of every message it accepted - who wrote it, where, under
// which nonce, with which cards - and that record, not anything the feed says, is what the
// Phase 2.1 tests compare the journal and the counters with.
//
// It answers the calls a feed makes: a bot create with nonce and enforce_nonce (a nonce it still
// remembers returns the message that nonce made), a webhook execute with wait=true (always a new
// message; a webhook has no nonce), the channel's messages, one message, single and bulk deletes,
// a webhook's own delete, and the channel's webhooks (list and create).
//
// What it can be told to do with a send (p21Action): refuse it, rate limit it, fail it with a
// server error, accept it and lose the reply, hold it at a barrier, answer with an empty body,
// answer without embeds, with another author, another channel or the embeds in another order.
// What it stores can differ from what it was sent (p21Discord.store): the ways a real Discord is
// suspected of changing a card's text are each one function here.
//
// A card is followed by an id the test puts in the embed's URL (p21Card). The feed never reads
// it; it is not part of a card's text; and it survives every change of the text, so two cards
// that look the same are still two cards to the record.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/yourname/dayz-killfeed/internal/repository"
)

const (
	p21BotID      = "bot" // newTestSession's own user id
	p21OtherBotID = "another-bot"
	p21CardURL    = "https://card.invalid/"
)

// p21Message is one message the fake accepted.
type p21Message struct {
	ID        string
	Channel   string
	AuthorID  string // the bot's id, or the webhook's id
	WebhookID string // "" for a message the bot wrote as itself
	Nonce     string
	Embeds    []discordgo.MessageEmbed // as stored (after store)
	Cards     []string                 // the cards' ids (p21Card), in order
	At        time.Time
	Deleted   bool
	DeletedBy string // "bot" or "hook:<id>"
	// Answered: a reply carrying this message left the fake at least once.
	Answered bool
}

// p21Send is one create request as the fake received it.
type p21Send struct {
	N       int // from 1, over bot and webhook sends
	Via     string
	Channel string
	Nonce   string
	Cards   []string
	Embeds  []discordgo.MessageEmbed
}

// p21Action is what the fake does with one send. The zero value accepts it and answers.
type p21Action struct {
	Status     int     // != 0: answer with this status and create nothing (unless Accept)
	Code       int     // Discord's JSON error code
	RetryAfter float64 // seconds, for a 429
	// Accept creates the message even though the answer is a failure (Status) or is lost.
	Accept bool
	// LoseReply closes the connection without an answer, after the message was created or not
	// (Accept).
	LoseReply bool
	// Hold is waited on before anything else is done with the request; Held, when set, is told.
	Hold <-chan struct{}
	Held chan<- int
	// Reply changes: an empty body, a message without embeds, another author, another channel,
	// the embeds in reverse order, no message id.
	EmptyBody, NoEmbeds, Reorder, NoID bool
	Author                             string
	ReplyChannel                       string
	ReplyWebhookID                     string
}

type p21Hook struct {
	ID, Token, Channel, Name string
	CreatorID, ApplicationID string
}

// p21Discord is the fake. One per test; its channels are routed to it by p21Discord.channel.
type p21Discord struct {
	t  testing.TB
	mu sync.Mutex

	seq      int64
	messages []*p21Message
	sends    []p21Send
	// nonces: author + "/" + nonce -> message. A real Discord remembers a nonce for a few minutes;
	// forgetNonces is that time passing.
	nonces map[string]*p21Message
	// nonceByChannel scopes a nonce to its channel too (the other reading of Discord's contract).
	nonceByChannel bool
	hooks          map[string]*p21Hook
	hookSeq        int

	// script decides each send; nil accepts everything.
	script func(s p21Send) p21Action
	// store is applied to every embed before it is kept: what Discord stores, and answers with,
	// instead of what it was sent.
	store func(e *discordgo.MessageEmbed)
	// historyFault, when set, answers a read of a channel's messages.
	historyFault func(channel string) p21Action
	// historyCap, when > 0, is the most messages one read returns whatever was asked.
	historyCap int
	// deleteFault, when set, answers a delete.
	deleteFault func(channel string, ids []string) p21Action
	// hookListFault answers a list of the channel's webhooks.
	hookListFault func(channel string) p21Action

	reads, deletes, hookLists, hookCreates, singleReads int
	now                                                 func() time.Time
}

var (
	p21HookRouter = &p21Hooks{byID: map[string]*p21Discord{}}
	p21Endpoints  sync.Once
	p21HookSeq    atomic.Int64
)

// p21Identity is a server whose feed identity is switched on.
type p21Identity struct{}

func (p21Identity) FeedIdentityForServer(context.Context, int64) (repository.FeedIdentitySettings, bool, error) {
	return repository.FeedIdentitySettings{Enabled: true, Name: "Synthetic Feed"}, true, nil
}

// p21Hooks routes /webhooks/<id>/... to the fake that owns the webhook.
type p21Hooks struct {
	mu   sync.RWMutex
	byID map[string]*p21Discord
}

func (h *p21Hooks) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v10/webhooks/")
	if rest == r.URL.Path {
		http.NotFound(w, r) // not a Discord path this test run knows: nothing leaves the machine
		return
	}
	id := strings.SplitN(rest, "/", 2)[0]
	h.mu.RLock()
	d := h.byID[id]
	h.mu.RUnlock()
	if d == nil {
		writeDiscordError(w, discordFault{status: 404, code: 10015})
		return
	}
	d.ServeHTTP(w, r)
}

// newP21Discord returns a fake and points discordgo's webhook endpoint at the test server the
// channel endpoint already points at (TestMain).
func newP21Discord(t testing.TB) *p21Discord {
	t.Helper()
	p21Endpoints.Do(func() {
		base := strings.TrimSuffix(discordgo.EndpointChannels, "channels/")
		if !strings.HasPrefix(base, "http://127.0.0.1:") {
			panic("p21: discordgo's channel endpoint is not the loopback test server: " + base)
		}
		discordgo.EndpointWebhooks = base + "webhooks/"
		testDiscord.mu.Lock()
		testDiscord.routes[""] = p21HookRouter // the dispatcher sends every non-channel path here
		testDiscord.mu.Unlock()
	})
	return &p21Discord{t: t, nonces: map[string]*p21Message{}, hooks: map[string]*p21Hook{}, now: time.Now}
}

// channel routes a new channel id to this fake for the length of the test.
func (d *p21Discord) channel(t *testing.T, base string) string {
	return testChannel(t, d, base)
}

// addHook puts a webhook in channel. creator is the user that made it (p21BotID for the bot's own).
func (d *p21Discord) addHook(channel, name, creator string) *p21Hook {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.addHookLocked(channel, name, creator)
}

func (d *p21Discord) addHookLocked(channel, name, creator string) *p21Hook {
	d.hookSeq++
	h := &p21Hook{ID: fmt.Sprintf("77%d", p21HookSeq.Add(1)), Token: fmt.Sprintf("tok%d", d.hookSeq), Channel: channel, Name: name, CreatorID: creator}
	d.hooks[h.ID] = h
	p21HookRouter.mu.Lock()
	p21HookRouter.byID[h.ID] = d
	p21HookRouter.mu.Unlock()
	d.t.Cleanup(func() {
		p21HookRouter.mu.Lock()
		delete(p21HookRouter.byID, h.ID)
		p21HookRouter.mu.Unlock()
	})
	return h
}

// seed puts a message in a channel that no request of the feed made: another bot's, a person's,
// a foreign webhook's. cards are p21Card embeds.
func (d *p21Discord) seed(channel, author, webhookID string, embeds ...*discordgo.MessageEmbed) *p21Message {
	d.mu.Lock()
	defer d.mu.Unlock()
	m := d.createLocked(channel, author, webhookID, "", embedValues(embeds))
	return m
}

func embedValues(in []*discordgo.MessageEmbed) []discordgo.MessageEmbed {
	out := make([]discordgo.MessageEmbed, 0, len(in))
	for _, e := range in {
		if e != nil {
			out = append(out, *e)
		}
	}
	return out
}

// p21Epoch is Discord's: a message id carries the time it was made.
const p21Epoch = int64(1420070400000)

func (d *p21Discord) createLocked(channel, author, webhookID, nonce string, embeds []discordgo.MessageEmbed) *p21Message {
	d.seq++
	at := d.now()
	id := strconv.FormatInt(((at.UnixMilli()-p21Epoch)<<22)|(d.seq&0x3fffff), 10)
	m := &p21Message{ID: id, Channel: channel, AuthorID: author, WebhookID: webhookID, Nonce: nonce, At: at}
	for _, e := range embeds {
		m.Cards = append(m.Cards, p21CardID(&e))
		stored := p21Copy(e)
		if d.store != nil {
			d.store(&stored)
		}
		m.Embeds = append(m.Embeds, stored)
	}
	d.messages = append(d.messages, m)
	return m
}

// p21Copy is a deep enough copy of an embed: the stored card shares nothing with the request's.
func p21Copy(e discordgo.MessageEmbed) discordgo.MessageEmbed {
	raw, _ := json.Marshal(e)
	var out discordgo.MessageEmbed
	_ = json.Unmarshal(raw, &out)
	return out
}

func (d *p21Discord) forgetNonces() {
	d.mu.Lock()
	d.nonces = map[string]*p21Message{}
	d.mu.Unlock()
}

func (d *p21Discord) nonceKey(author, channel, nonce string) string {
	if d.nonceByChannel {
		return author + "/" + channel + "/" + nonce
	}
	return author + "/" + nonce
}

func (d *p21Discord) messageJSON(m *p21Message) map[string]any {
	author := map[string]any{"id": m.AuthorID, "bot": m.AuthorID != "someone", "username": "Champion"}
	out := map[string]any{"id": m.ID, "channel_id": m.Channel, "author": author, "timestamp": m.At.UTC().Format(time.RFC3339Nano),
		"type": 0, "content": "", "embeds": m.Embeds}
	if m.WebhookID != "" {
		out["webhook_id"] = m.WebhookID
	}
	return out
}

func (d *p21Discord) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/v10/channels/"):
		parts := strings.Split(strings.TrimPrefix(path, "/api/v10/channels/"), "/")
		ch := parts[0]
		switch {
		case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "messages":
			d.serveSend(w, r, "bot", ch, p21BotID, "")
		case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "messages":
			d.serveHistory(w, r, ch)
		case r.Method == http.MethodGet && len(parts) == 3 && parts[1] == "messages":
			d.serveOne(w, ch, parts[2])
		case r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "bulk-delete":
			var body struct {
				Messages []string `json:"messages"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			d.serveDelete(w, ch, body.Messages, "bot")
		case r.Method == http.MethodDelete && len(parts) == 3 && parts[1] == "messages":
			d.serveDelete(w, ch, []string{parts[2]}, "bot")
		case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "webhooks":
			d.serveHookList(w, ch)
		case r.Method == http.MethodPost && len(parts) == 2 && parts[1] == "webhooks":
			d.serveHookCreate(w, r, ch)
		default:
			w.WriteHeader(404)
		}
	case strings.HasPrefix(path, "/api/v10/webhooks/"):
		parts := strings.Split(strings.TrimPrefix(path, "/api/v10/webhooks/"), "/")
		d.mu.Lock()
		hook := d.hooks[parts[0]]
		d.mu.Unlock()
		if hook == nil || len(parts) < 2 || parts[1] != hook.Token {
			writeDiscordError(w, discordFault{status: 404, code: 10015})
			return
		}
		switch {
		case r.Method == http.MethodPost && len(parts) == 2:
			d.serveSend(w, r, "hook", hook.Channel, hook.ID, hook.ID)
		case r.Method == http.MethodDelete && len(parts) == 4 && parts[2] == "messages":
			d.serveDelete(w, hook.Channel, []string{parts[3]}, "hook:"+hook.ID)
		default:
			w.WriteHeader(404)
		}
	default:
		w.WriteHeader(404)
	}
}

func (d *p21Discord) serveSend(w http.ResponseWriter, r *http.Request, via, ch, author, webhookID string) {
	var body struct {
		Embeds       []discordgo.MessageEmbed `json:"embeds"`
		Nonce        string                   `json:"nonce"`
		EnforceNonce bool                     `json:"enforce_nonce"`
	}
	raw, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(raw, &body); err != nil {
		writeDiscordError(w, discordFault{status: 400, code: 50109})
		return
	}
	send := p21Send{Via: via, Channel: ch, Nonce: body.Nonce, Embeds: body.Embeds}
	for i := range body.Embeds {
		send.Cards = append(send.Cards, p21CardID(&body.Embeds[i]))
	}
	d.mu.Lock()
	send.N = len(d.sends) + 1
	d.sends = append(d.sends, send)
	script := d.script
	d.mu.Unlock()
	var act p21Action
	if script != nil {
		act = script(send)
	}
	if act.Hold != nil {
		if act.Held != nil {
			select {
			case act.Held <- send.N:
			default: // nobody is waiting to hear of it any more
			}
		}
		select {
		case <-act.Hold:
		case <-r.Context().Done():
			return // the client went away while the request was held: nothing was created
		}
	}
	// Discord's own limits: more than ten embeds, or more than 6000 characters in them, is a 400.
	chars := 0
	for i := range body.Embeds {
		chars += embedChars(&body.Embeds[i])
	}
	if act.Status == 0 && (len(body.Embeds) > 10 || chars > 6000 || len(body.Embeds) == 0) {
		act = p21Action{Status: 400, Code: 50035}
	}
	var msg *p21Message
	if act.Status == 0 || act.Accept {
		d.mu.Lock()
		if via == "bot" && body.EnforceNonce && body.Nonce != "" {
			msg = d.nonces[d.nonceKey(author, ch, body.Nonce)]
		}
		if msg == nil {
			msg = d.createLocked(ch, author, webhookID, body.Nonce, body.Embeds)
			if via == "bot" && body.Nonce != "" {
				d.nonces[d.nonceKey(author, ch, body.Nonce)] = msg
			}
		}
		d.mu.Unlock()
	}
	if act.LoseReply {
		p21Drop(w)
		return
	}
	if act.Status != 0 {
		writeDiscordError(w, discordFault{status: act.Status, code: act.Code, retryAfter: act.RetryAfter})
		return
	}
	if via == "hook" && r.URL.Query().Get("wait") != "true" {
		w.WriteHeader(204)
		return
	}
	d.mu.Lock()
	msg.Answered = true
	out := d.messageJSON(msg)
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case act.EmptyBody:
		w.WriteHeader(200)
		return
	case act.NoEmbeds:
		out["embeds"] = []discordgo.MessageEmbed{}
	case act.Reorder:
		rev := append([]discordgo.MessageEmbed(nil), msg.Embeds...)
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		out["embeds"] = rev
	}
	if act.NoID {
		out["id"] = ""
	}
	if act.Author != "" {
		out["author"] = map[string]any{"id": act.Author, "bot": true, "username": "Champion"}
	}
	if act.ReplyChannel != "" {
		out["channel_id"] = act.ReplyChannel
	}
	if act.ReplyWebhookID != "" {
		out["webhook_id"] = act.ReplyWebhookID
	}
	_ = json.NewEncoder(w).Encode(out)
}

// p21Drop ends the request without an answer: the client sees a broken connection.
func p21Drop(w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		panic("p21: the test server cannot drop a connection")
	}
	conn, _, err := hj.Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

func (d *p21Discord) serveHistory(w http.ResponseWriter, r *http.Request, ch string) {
	d.mu.Lock()
	d.reads++
	fault := d.historyFault
	d.mu.Unlock()
	if fault != nil {
		if act := fault(ch); act.Status != 0 || act.LoseReply {
			if act.LoseReply {
				p21Drop(w)
				return
			}
			writeDiscordError(w, discordFault{status: act.Status, code: act.Code, retryAfter: act.RetryAfter})
			return
		}
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	before := r.URL.Query().Get("before")
	d.mu.Lock()
	if d.historyCap > 0 && limit > d.historyCap {
		limit = d.historyCap
	}
	out := []map[string]any{}
	for i := len(d.messages) - 1; i >= 0 && len(out) < limit; i-- {
		m := d.messages[i]
		if m.Channel != ch || m.Deleted {
			continue
		}
		if before != "" && !p21Older(m.ID, before) {
			continue
		}
		out = append(out, d.messageJSON(m))
	}
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func p21Older(id, than string) bool {
	a, _ := strconv.ParseInt(id, 10, 64)
	b, _ := strconv.ParseInt(than, 10, 64)
	return a < b
}

func (d *p21Discord) serveOne(w http.ResponseWriter, ch, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.singleReads++
	for _, m := range d.messages {
		if m.ID == id && m.Channel == ch && !m.Deleted {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(d.messageJSON(m))
			return
		}
	}
	writeDiscordError(w, discordFault{status: 404, code: 10008})
}

func (d *p21Discord) serveDelete(w http.ResponseWriter, ch string, ids []string, by string) {
	d.mu.Lock()
	d.deletes++
	fault := d.deleteFault
	d.mu.Unlock()
	if fault != nil {
		if act := fault(ch, ids); act.Status != 0 {
			writeDiscordError(w, discordFault{status: act.Status, code: act.Code, retryAfter: act.RetryAfter})
			return
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	found := 0
	for _, m := range d.messages {
		for _, id := range ids {
			if m.ID != id || m.Channel != ch || m.Deleted {
				continue
			}
			// As Discord: a webhook deletes only its own messages; the bot deletes its own (the
			// fake's bot has no Manage Messages, so another author's message is a 403).
			if (strings.HasPrefix(by, "hook:") && m.WebhookID != strings.TrimPrefix(by, "hook:")) || (by == "bot" && m.AuthorID != p21BotID) {
				writeDiscordError(w, discordFault{status: 403, code: 50013})
				return
			}
			m.Deleted, m.DeletedBy = true, by
			found++
		}
	}
	if found == 0 && len(ids) == 1 {
		writeDiscordError(w, discordFault{status: 404, code: 10008})
		return
	}
	w.WriteHeader(204)
}

func (d *p21Discord) hookJSON(h *p21Hook) map[string]any {
	out := map[string]any{"id": h.ID, "type": 1, "name": h.Name, "channel_id": h.Channel, "token": h.Token}
	if h.CreatorID != "" {
		out["user"] = map[string]any{"id": h.CreatorID, "bot": true}
	}
	if h.ApplicationID != "" {
		out["application_id"] = h.ApplicationID
	}
	return out
}

func (d *p21Discord) serveHookList(w http.ResponseWriter, ch string) {
	d.mu.Lock()
	d.hookLists++
	fault := d.hookListFault
	d.mu.Unlock()
	if fault != nil {
		if act := fault(ch); act.Status != 0 {
			writeDiscordError(w, discordFault{status: act.Status, code: act.Code})
			return
		}
	}
	d.mu.Lock()
	out := []map[string]any{}
	ids := make([]string, 0, len(d.hooks))
	for id := range d.hooks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if h := d.hooks[id]; h.Channel == ch {
			out = append(out, d.hookJSON(h))
		}
	}
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (d *p21Discord) serveHookCreate(w http.ResponseWriter, r *http.Request, ch string) {
	var body struct {
		Name string `json:"name"`
	}
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	d.mu.Lock()
	d.hookCreates++
	h := d.addHookLocked(ch, body.Name, p21BotID)
	out := d.hookJSON(h)
	d.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// ---- the record, as the tests read it ---------------------------------------------------------

// shown is the ids of the cards visible in channel, oldest message first, each card as often as
// it is there.
func (d *p21Discord) shown(channel string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, m := range d.messages {
		if m.Channel == channel && !m.Deleted {
			out = append(out, m.Cards...)
		}
	}
	return out
}

// accepted is how often each card was accepted into any message, deleted or not.
func (d *p21Discord) accepted() map[string]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]int{}
	for _, m := range d.messages {
		for _, c := range m.Cards {
			out[c]++
		}
	}
	return out
}

// log is a copy of the sends received and the messages kept.
func (d *p21Discord) log() ([]p21Send, []p21Message) {
	d.mu.Lock()
	defer d.mu.Unlock()
	msgs := make([]p21Message, len(d.messages))
	for i, m := range d.messages {
		msgs[i] = *m
	}
	return append([]p21Send(nil), d.sends...), msgs
}

func (d *p21Discord) sendCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.sends)
}

// positions is the card positions of every send received: a card sent twice counts twice.
func (d *p21Discord) positions() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, s := range d.sends {
		n += len(s.Cards)
	}
	return n
}

// duplicates is the cards accepted more than once, sorted.
func (d *p21Discord) duplicates() []string {
	var out []string
	for id, n := range d.accepted() {
		if n > 1 {
			out = append(out, fmt.Sprintf("%s x%d", id, n))
		}
	}
	sort.Strings(out)
	return out
}

// ---- cards -------------------------------------------------------------------------------------

// p21Card is a synthetic kill card in the shape of a customised design: a title, a description
// of several lines, fields, a footer. id is the card's identity in the fake's record. text is
// free: two cards may carry the same text under different ids.
func p21Card(id, text string) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{
		URL:         p21CardURL + id,
		Title:       "PLAYER ELIMINATED",
		Description: text,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Weapon", Value: "M4-A1", Inline: true},
			{Name: "Distance", Value: "112.4m", Inline: true},
		},
		Footer: &discordgo.MessageEmbedFooter{Text: "Synthetic Server"},
	}
}

func p21CardID(e *discordgo.MessageEmbed) string {
	if e == nil {
		return ""
	}
	if strings.HasPrefix(e.URL, p21CardURL) {
		return strings.TrimPrefix(e.URL, p21CardURL)
	}
	return e.Title // cards of the older rigs are named by their title
}

func p21IDs(prefix string, from, to int) []string {
	var out []string
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprintf("%s%03d", prefix, i))
	}
	return out
}

// ---- what a real Discord is suspected of doing to a card's text (hypotheses, SPEC 1) -------------

var p21CustomEmoji = regexp.MustCompile(`<a?:([A-Za-z0-9_]+):[0-9]+>`)

func p21EachText(e *discordgo.MessageEmbed, f func(string) string) {
	e.Title, e.Description = f(e.Title), f(e.Description)
	for _, fld := range e.Fields {
		if fld != nil {
			fld.Name, fld.Value = f(fld.Name), f(fld.Value)
		}
	}
	if e.Footer != nil {
		e.Footer.Text = f(e.Footer.Text)
	}
	if e.Author != nil {
		e.Author.Name = f(e.Author.Name)
	}
}

// p21StoreEmojiFallback: a custom emoji the sender may not use is stored as its name.
func p21StoreEmojiFallback(e *discordgo.MessageEmbed) {
	p21EachText(e, func(s string) string { return p21CustomEmoji.ReplaceAllString(s, ":$1:") })
}

// p21StoreLineTrim: the spaces at the end of every line are not stored.
func p21StoreLineTrim(e *discordgo.MessageEmbed) {
	p21EachText(e, func(s string) string {
		lines := strings.Split(s, "\n")
		for i := range lines {
			lines[i] = strings.TrimRight(lines[i], " \t")
		}
		return strings.Join(lines, "\n")
	})
}

// p21StoreLF: a CR LF line ending is stored as LF.
func p21StoreLF(e *discordgo.MessageEmbed) {
	p21EachText(e, func(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") })
}

// p21StoreNoZeroWidth: zero-width characters are not stored.
func p21StoreNoZeroWidth(e *discordgo.MessageEmbed) {
	p21EachText(e, func(s string) string { return strings.NewReplacer("\u200b", "", "\u200d", "", "\ufeff", "").Replace(s) })
}

// p21StoreDropEmptyFields: a field without a name or a value is not stored.
func p21StoreDropEmptyFields(e *discordgo.MessageEmbed) {
	keep := e.Fields[:0]
	for _, f := range e.Fields {
		if f != nil && strings.TrimSpace(f.Name) != "" && strings.TrimSpace(f.Value) != "" {
			keep = append(keep, f)
		}
	}
	e.Fields = keep
}

// p21StoreEvery: every text is stored changed (a marker in front of it).
func p21StoreEvery(e *discordgo.MessageEmbed) {
	p21EachText(e, func(s string) string {
		if s == "" {
			return s
		}
		return "\u2063" + s
	})
}

// ---- a feed on the fake -----------------------------------------------------------------------

// p21Feed is an immediate (or rotating) feed posting to one channel of the fake through a real
// session. hooked sends through a feed identity (a webhook).
func p21Feed(t *testing.T, d *p21Discord, channel, mode string, maxItems int, hooked bool) *RotatingFeed {
	t.Helper()
	s := newTestSession(t, 5*time.Second)
	store := NewInMemorySetupStore()
	_ = store.Save(GuildSetup{GuildID: "g-" + channel, KillfeedChannelID: channel})
	var api rotatingFeedAPI = NewFeedSession(s)
	if hooked {
		ids := NewFeedIdentity(p21Identity{})
		api = ids.Sender(NewFeedSession(s), 7).(rotatingFeedAPI)
	}
	f := NewRotatingFeed(api, store, "g-"+channel, func(g *GuildSetup) string { return g.KillfeedChannelID }, time.Hour, maxItems)
	f.SetMode(mode)
	return f
}
