// SPDX-License-Identifier: Apache-2.0

package phonesync

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-zalo/pkg/zalolib"
)

// Request/flow constants from ctdozlite (chat.rs, history_sync.rs) and the
// Zalo PC main-startup bundle.
const (
	MaxQueriesPerRequest   = 25
	DefaultBatchSize       = 2000
	MaxTimestamp           = 9_007_199_254_740_991 // Number.MAX_SAFE_INTEGER
	PriorityHigh           = 0
	PriorityNormal         = 1
	convDiscoveryPageLimit = 1000
	maxConvDiscoveryPages  = 10
	fullMessageLimit       = 100_000
	requestAckTimeout      = 10 * time.Second
	disposeAckTimeout      = 3 * time.Second
	wakeupAckTimeout       = 3 * time.Second
	batchTimeout           = 30 * time.Second
	wakeupTimeout          = 180 * time.Second
	sessionRecordTimeout   = 60 * time.Second
	quietGrace             = 3 * time.Second
	defaultFirstResponse   = 60 * time.Second
	defaultConfirmTimeout  = 5 * time.Minute
	maxBatchesPerSession   = 512
	// maxMissedRounds bounds how often groups of chats that the phone did
	// not finish sending are requested again.
	maxMissedRounds  = 2
	missedRoundDelay = 5 * time.Second
	// maxSingleResolves bounds the one-id-at-a-time gid/decrypt retries made
	// after a batched lookup failed, so one bad id cannot hide a whole chunk.
	maxSingleResolves = 50
)

var (
	ErrV2Unavailable = errors.New("zalo phone sync v2 is unavailable for this account (server asked for the legacy v1 flow)")
	ErrRejected      = errors.New("the sync request was declined on the phone")
	ErrCancelled     = errors.New("the sync was cancelled on the phone")
	ErrPhoneBusy     = errors.New("the phone is busy with another backup or sync")
	ErrLowStorage    = errors.New("the phone does not have enough free storage to package messages")
	ErrPhoneLogout   = errors.New("Zalo on the phone logged out during the sync")
	ErrNoResponse    = errors.New("the phone did not respond to the sync request")
	ErrBatchTimeout  = errors.New("timed out waiting for the next batch from the phone (keep Zalo open on the phone)")
	ErrConfirmWait   = errors.New("timed out waiting for the sync to be approved on the phone")
	errNoData        = errors.New("phone reported no data for these conversations")
	// errUnfinished means the phone went quiet after sending only a part.
	errUnfinished = errors.New("the phone stopped before it finished sending")
)

// newEphemeralKey creates the per-session key; tests replace it to replay
// golden vectors.
var newEphemeralKey = GenerateKeyPair

// API is the HTTP side of the sync: global id resolution and batch download.
type API interface {
	// DecryptGlobalIDs maps global noised ids to numeric ids (/api/gid/decrypt).
	DecryptGlobalIDs(ctx context.Context, ids []string) (map[string]string, error)
	// Download fetches one encrypted batch from a trusted Zalo URL.
	Download(ctx context.Context, url string) ([]byte, error)
}

// Stage is a coarse progress step reported to the user.
type Stage int

const (
	StageRequesting Stage = iota
	StageWaitingConfirm
	StageConfirmed
	StagePhoneIdle
	StageDiscovered
	StageReceiving
	StageDone
)

// Progress is one progress report.
type Progress struct {
	Drops         DropCounts
	Stage         Stage
	Conversations int
	Messages      int
}

// SyncedMessage is one normalized message from the phone.
type SyncedMessage struct {
	// ThreadID is the conversation id: the bare numeric peer id for a 1:1
	// chat, or GroupIDPrefix + the numeric group id for a group.
	ThreadID string
	IsGroup  bool
	// GroupID is the bare numeric group id for group messages.
	GroupID   string
	MsgID     string
	CliMsgID  string
	SenderID  string
	FromSelf  bool
	MsgType   int32
	Timestamp int64
	// Kind is text, photo, gif, video, voice, file, sticker, link, location,
	// call, poll, system or unsupported.
	Kind     string
	Text     string
	MediaURL string
	FileName string
	// ThumbURL is the attachment thumbnail, when the phone sent one.
	ThumbURL string
	// MediaMissing is set for a media kind (photo, gif, video, voice, file,
	// sticker) whose attachment carried no download URL. The row is kept;
	// the URL has to be renewed, cloud-downloaded or (for stickers) looked
	// up by StickerCatID/StickerID before media can be shown.
	MediaMissing bool
	StickerCatID int32
	StickerID    int32
	// ReplyTo is the server id of the message this one quotes, and ReplyText
	// the preview that the sender attached.
	ReplyTo   string
	ReplyText string
	// Mentions refer to Text and carry resolved user ids.
	Mentions []zalolib.Mention
}

// GroupIDPrefix is the Zalo client's GROUPID_PREFIX: a group conversation id
// is "g" + the raw group id. 1:1 conversation ids stay bare.
const GroupIDPrefix = "g"

// ConversationID returns the conversation id for a resolved numeric chat id.
func ConversationID(localID string, group bool) string {
	if group {
		return GroupIDPrefix + localID
	}
	return localID
}

// Options configures one sync run.
type Options struct {
	UIN        string
	DeviceName string
	Identity   *KeyPair
	TempKey    string
	// OnlyThread restricts the message request and its response to a single
	// resolved conversation. Discovery still requires the phone's chat index.
	OnlyThread string
	// Since returns the newest completed transfer timestamp (ms) for a
	// conversation (SyncedMessage.ThreadID, so "g"-prefixed for groups) so
	// messages at and after that timestamp are requested. Nil or 0 means full history.
	// Group and 1:1 partitions are both requested.
	Since func(threadID string) int64
	// FirstResponseTimeout bounds the wait for the phone's first reaction.
	FirstResponseTimeout time.Duration
	// ConfirmTimeout bounds the wait for the user to approve on the phone.
	ConfirmTimeout time.Duration
	OnProgress     func(Progress)
	// OnMessages persists one decoded batch. Returning an error aborts the run.
	OnMessages func(ctx context.Context, msgs []SyncedMessage) error
}

// Result summarizes a run.
type Result struct {
	Conversations int
	Messages      int
	// Dropped is the total of every counter in Drops.
	Dropped int
	Drops   DropCounts
	// MissingMedia counts kept media without a URL or usable sticker identity.
	MissingMedia int
	// Unfinished holds the ThreadIDs of requested conversations that the
	// phone did not completely send.
	Unfinished map[string]bool
	Warnings   []string
}

// DropCounts says why rows were not delivered. Conversation counters count
// conversations; the others count messages.
type DropCounts struct {
	// UnroutableConversations: a discovered conversation whose id did not
	// resolve to a numeric id, or that is the account itself.
	UnroutableConversations int
	// UnresolvedThread: messages in a partition whose id did not resolve.
	UnresolvedThread int
	// UnresolvedSender: the sender global id could not be mapped by
	// /api/gid/decrypt, so the sender is unknown and nothing is guessed.
	UnresolvedSender int
	// UnknownSender: the sender resolved (or was numeric) but is neither the
	// account nor the 1:1 peer, or was empty.
	UnknownSender int
	// Recalled: recalls and deletions (types 36 and 33), dropped on purpose.
	Recalled int
	// NoID: neither a global nor a client message id.
	NoID int
	// NoTimestamp: missing timestamp.
	NoTimestamp int
}

type dropReason int

const (
	keep dropReason = iota
	dropUnresolvedSender
	dropUnknownSender
	dropRecalled
	dropNoID
	dropNoTimestamp
)

func (ru *run) countDrop(reason dropReason, n int) {
	if n <= 0 {
		return
	}
	d := &ru.result.Drops
	switch reason {
	case dropUnresolvedSender:
		d.UnresolvedSender += n
	case dropUnknownSender:
		d.UnknownSender += n
	case dropRecalled:
		d.Recalled += n
	case dropNoID:
		d.NoID += n
	case dropNoTimestamp:
		d.NoTimestamp += n
	default:
		return
	}
	ru.result.Dropped += n
}

// Runner executes phone history syncs over a control socket.
type Runner struct {
	Socket *Socket
	API    API
	Log    zerolog.Logger

	mu       sync.Mutex
	sessions map[string]chan ControlEvent
	tempKey  string
	running  bool
}

// NewRunner builds a runner. The caller wires the socket's onEvent to
// runner.HandleEvent.
func NewRunner(api API, log zerolog.Logger) *Runner {
	return &Runner{API: api, Log: log, sessions: make(map[string]chan ControlEvent)}
}

// HandleEvent routes socket frames to the active sync sessions. It is safe
// to call from the socket read loop.
func (r *Runner) HandleEvent(evt Event) {
	if !isControlCmd(evt.Cmd) {
		return
	}
	var dataNode any = evt.Payload
	if d, ok := evt.Payload["data"]; ok {
		dataNode = d
	}
	for _, ce := range ExtractControlEvents(dataNode) {
		if ce.Kind == CtrlTransferAfterLogin {
			r.mu.Lock()
			r.tempKey = ce.TempKey
			r.mu.Unlock()
			continue
		}
		r.mu.Lock()
		var targets []chan ControlEvent
		if ce.SyncID != "" {
			if ch, ok := r.sessions[ce.SyncID]; ok {
				targets = append(targets, ch)
			}
		} else if ce.V2 {
			for _, ch := range r.sessions {
				targets = append(targets, ch)
			}
		}
		r.mu.Unlock()
		if len(targets) == 0 {
			if ce.SyncID != "" && ce.Kind == CtrlBatch {
				r.Log.Debug().Str("sync_id", ce.SyncID).Msg("Ignoring phone sync batch for an unknown session")
			}
			continue
		}
		for _, ch := range targets {
			select {
			case ch <- ce:
			default:
				r.Log.Warn().Str("sync_id", ce.SyncID).Str("kind", ce.Kind.String()).Msg("Phone sync event queue is full, dropping control")
			}
		}
	}
}

// TempKey returns the latest transfer_after_login temp key, if any.
func (r *Runner) TempKey() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tempKey
}

type run struct {
	r         *Runner
	opts      Options
	ussidx    int
	confirmed bool
	noise     map[string]string
	// unresolved holds global ids that gid/decrypt could not map in this
	// run, so later batches do not ask again for each message.
	unresolved map[string]bool
	result     Result
}

func newRun(r *Runner, opts Options) *run {
	return &run{r: r, opts: opts, noise: map[string]string{}, unresolved: map[string]bool{}}
}

// Run performs conversation discovery and a full message sync. Only one run
// may be active per runner.
func (r *Runner) Run(ctx context.Context, opts Options) (*Result, error) {
	if opts.Identity == nil {
		return nil, errors.New("phone sync: missing identity key")
	}
	if r.Socket == nil {
		return nil, errors.New("phone sync: missing control socket")
	}
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return nil, errors.New("a phone sync is already running")
	}
	r.running = true
	if opts.TempKey == "" {
		opts.TempKey = r.tempKey
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()
	}()
	if opts.FirstResponseTimeout <= 0 {
		opts.FirstResponseTimeout = defaultFirstResponse
	}
	if opts.ConfirmTimeout <= 0 {
		opts.ConfirmTimeout = defaultConfirmTimeout
	}
	if opts.DeviceName == "" {
		opts.DeviceName = "DESKTOP"
	}
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err := r.Socket.WaitConnected(waitCtx)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("phone sync: control socket did not connect: %w", err)
	}
	return newRun(r, opts).execute(ctx)
}

func (ru *run) progress(p Progress) {
	if ru.opts.OnProgress != nil {
		p.Drops = ru.result.Drops
		ru.opts.OnProgress(p)
	}
}

type target struct {
	partition string
	threadID  string
	isGroup   bool
	lastTS    int64
}

func (ru *run) execute(ctx context.Context) (*Result, error) {
	ru.progress(Progress{Stage: StageRequesting})
	var convs []Conversation
	to := int64(MaxTimestamp)
	for page := 0; page < maxConvDiscoveryPages; page++ {
		out, err := ru.session(ctx, "conversation", PriorityHigh, []query{{Partition: "", From: 0, To: to, Limit: convDiscoveryPageLimit}})
		if err != nil {
			if len(convs) > 0 && !errors.Is(err, context.Canceled) {
				ru.result.Warnings = append(ru.result.Warnings, "conversation discovery stopped early: "+err.Error())
				break
			}
			return &ru.result, err
		}
		convs = append(convs, out.convs...)
		if len(out.convs) < convDiscoveryPageLimit {
			break
		}
		var minTS int64
		for _, c := range out.convs {
			if ts := int64(c.LastTS); ts > 0 && (minTS == 0 || ts < minTS) {
				minTS = ts
			}
		}
		if minTS == 0 {
			break
		}
		if minTS >= to {
			ru.result.Warnings = append(ru.result.Warnings, "conversation page timestamp did not advance, some chats may be missing")
			break
		}
		if minTS <= 0 {
			break
		}
		to = minTS
		if page+1 == maxConvDiscoveryPages {
			ru.result.Warnings = append(ru.result.Warnings, "phone discovery reached its page limit")
		}
	}
	targets := ru.resolveTargets(ctx, convs)
	ru.result.Conversations = len(targets)
	ru.progress(Progress{Stage: StageDiscovered, Conversations: len(targets)})
	if len(targets) == 0 {
		ru.progress(Progress{Stage: StageDone, Conversations: 0})
		return &ru.result, nil
	}
	var queries []query
	var threads []string
	ru.result.Unfinished = map[string]bool{}
	for _, t := range targets {
		from := int64(0)
		if ru.opts.Since != nil {
			if since := ru.opts.Since(t.threadID); since > 0 {
				if t.lastTS > 0 && since > t.lastTS {
					continue
				}
				// Include the boundary millisecond. Another message can share it.
				from = since
			}
		}
		queries = append(queries, query{Partition: t.partition, From: from, To: MaxTimestamp, Limit: fullMessageLimit})
		threads = append(threads, t.threadID)
		ru.result.Unfinished[t.threadID] = true
	}
	var todo []int
	for start := 0; start < len(queries); start += MaxQueriesPerRequest {
		todo = append(todo, start)
	}
	// The phone can go quiet in the middle of a group, such as when Zalo is
	// sent to the background. Ask for those groups again after the others.
	for round := 0; len(todo) > 0; round++ {
		var missed []int
		timeouts := 0
		for _, start := range todo {
			end := min(start+MaxQueriesPerRequest, len(queries))
			before := ru.result
			_, err := ru.session(ctx, "message", PriorityNormal, queries[start:end])
			switch {
			case err == nil, errors.Is(err, errNoData):
				timeouts = 0
				if err != nil {
					ru.r.Log.Debug().Int("chunk_start", start).Msg("Phone reported no data for sync chunk")
				}
				for _, id := range threads[start:end] {
					delete(ru.result.Unfinished, id)
				}
				continue
			case errors.Is(err, errUnfinished):
				timeouts = 0
			case errors.Is(err, ErrBatchTimeout) && timeouts < 2:
				timeouts++
			default:
				ru.progress(Progress{Stage: StageDone, Conversations: ru.result.Conversations, Messages: ru.result.Messages})
				return &ru.result, err
			}
			ru.r.Log.Warn().Err(err).Int("chunk_start", start).Int("round", round).Msg("Phone did not finish a sync chunk")
			missed = append(missed, start)
			if round < maxMissedRounds {
				// The next request sends these messages again.
				ru.result = before
			}
		}
		if len(missed) == 0 || round == maxMissedRounds {
			break
		}
		todo = missed
		select {
		case <-ctx.Done():
			return &ru.result, ctx.Err()
		case <-time.After(missedRoundDelay):
		}
	}
	ru.progress(Progress{Stage: StageDone, Conversations: ru.result.Conversations, Messages: ru.result.Messages})
	ru.summarizeDrops()
	return &ru.result, nil
}

// summarizeDrops adds counts (never ids) for rows that were not delivered.
func (ru *run) summarizeDrops() {
	d := ru.result.Drops
	if d.UnresolvedSender > 0 {
		ru.result.Warnings = append(ru.result.Warnings, fmt.Sprintf("%d messages skipped: the sender id could not be resolved", d.UnresolvedSender))
	}
	if d.UnknownSender > 0 {
		ru.result.Warnings = append(ru.result.Warnings, fmt.Sprintf("%d messages skipped: the sender is not a member of that chat", d.UnknownSender))
	}
	if d.UnresolvedThread > 0 {
		ru.result.Warnings = append(ru.result.Warnings, fmt.Sprintf("%d messages skipped: the chat id could not be resolved", d.UnresolvedThread))
	}
	if ru.result.MissingMedia > 0 {
		ru.result.Warnings = append(ru.result.Warnings, fmt.Sprintf("%d media messages were kept without a download URL", ru.result.MissingMedia))
	}
}

func bareConvID(raw string) (bare string, group bool) {
	raw = strings.TrimSpace(raw)
	for _, p := range []string{"group/", "group_"} {
		if rest, ok := strings.CutPrefix(raw, p); ok {
			return rest, true
		}
	}
	for _, p := range []string{"oneone/", "oneone_"} {
		if rest, ok := strings.CutPrefix(raw, p); ok {
			return rest, false
		}
	}
	if rest, ok := strings.CutPrefix(raw, "g"); ok && rest != "" && !strings.HasPrefix(raw, "group") {
		if isDigits(rest) {
			return rest, true
		}
	}
	return raw, false
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func (ru *run) resolveIDs(ctx context.Context, ids []string) {
	var missing []string
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || isDigits(id) || seen[id] || ru.unresolved[id] {
			continue
		}
		seen[id] = true
		if _, ok := ru.noise[id]; !ok && IsGlobalNoisedID(id) {
			missing = append(missing, id)
		}
	}
	store := func(resolved map[string]string) {
		for g, l := range resolved {
			if l = strings.TrimSpace(l); l != "" && l != "0" {
				ru.noise[strings.TrimSpace(g)] = l
			}
		}
	}
	prune := func() {
		next := missing[:0]
		for _, id := range missing {
			if _, ok := ru.noise[id]; !ok {
				next = append(next, id)
			}
		}
		missing = next
	}
	// errored holds ids whose batched lookup returned an error, as opposed
	// to a successful lookup that simply did not map them.
	errored := map[string]bool{}
	for attempt := 0; attempt < 2 && len(missing) > 0; attempt++ {
		for i := 0; i < len(missing); i += 100 {
			chunk := missing[i:min(i+100, len(missing))]
			resolved, err := ru.r.API.DecryptGlobalIDs(ctx, chunk)
			store(resolved)
			if err != nil {
				for _, id := range chunk {
					errored[id] = true
				}
				ru.r.Log.Warn().Err(err).Int("remaining", len(missing)).Msg("Failed to resolve Zalo global ids")
			}
		}
		prune()
	}
	// A batched lookup can fail as a whole because of one id; retry the ids
	// of failed batches one at a time before giving up on them.
	singles := 0
	for _, id := range missing {
		if !errored[id] || singles >= maxSingleResolves || ctx.Err() != nil {
			continue
		}
		singles++
		resolved, err := ru.r.API.DecryptGlobalIDs(ctx, []string{id})
		store(resolved)
		if err != nil {
			ru.r.Log.Debug().Err(err).Msg("Failed to resolve a single Zalo global id")
		}
	}
	prune()
	if ctx.Err() != nil {
		return
	}
	for _, id := range missing {
		ru.unresolved[id] = true
	}
	if len(missing) > 0 {
		ru.r.Log.Warn().Int("unresolved", len(missing)).Msg("Some Zalo global ids could not be resolved")
	}
}

func (ru *run) local(id string) string {
	id = strings.TrimSpace(id)
	if l, ok := ru.noise[id]; ok {
		return l
	}
	return id
}

func (ru *run) resolveTargets(ctx context.Context, convs []Conversation) []target {
	ids := make([]string, 0, len(convs))
	for _, c := range convs {
		bare, _ := bareConvID(c.ConvID)
		ids = append(ids, bare)
	}
	ru.resolveIDs(ctx, ids)
	var out []target
	seen := map[string]bool{}
	for _, c := range convs {
		bare, group := bareConvID(c.ConvID)
		group = group || c.ConvType == 2
		if c.LastTS == 0 && (c.LastGlobalID == "" || c.LastGlobalID == "0") {
			continue
		}
		localID := ru.local(bare)
		if !isDigits(localID) || localID == "0" || (!group && localID == ru.opts.UIN) {
			ru.result.Drops.UnroutableConversations++
			ru.result.Dropped++
			continue
		}
		key := ConversationID(localID, group)
		if (ru.opts.OnlyThread != "" && key != ru.opts.OnlyThread) || seen[key] {
			continue
		}
		seen[key] = true
		partition := "oneone/" + bare
		if group {
			partition = "group/" + bare
		}
		out = append(out, target{partition: partition, threadID: key, isGroup: group, lastTS: int64(c.LastTS)})
	}
	return out
}

type query struct {
	Partition string `json:"partition"`
	From      int64  `json:"from"`
	To        int64  `json:"to"`
	Limit     int64  `json:"limit"`
}

type sessionOutput struct {
	counts   map[string]int
	convs    []Conversation
	messages int
}

func randomBase62(n int) (string, error) {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, n)
	max := big.NewInt(int64(len(alphabet)))
	for i := range out {
		v, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		out[i] = alphabet[v.Int64()]
	}
	return string(out), nil
}

type batchRef struct {
	url   string
	btype int
	idx   int
}

// session runs one cmd 590 request to completion and disposes it.
func (ru *run) session(ctx context.Context, reqType string, priority int, queries []query) (*sessionOutput, error) {
	ek, err := newEphemeralKey()
	if err != nil {
		return nil, err
	}
	defer ek.Wipe()
	syncID, err := randomBase62(32)
	if err != nil {
		return nil, err
	}
	events := make(chan ControlEvent, 1024)
	r := ru.r
	r.mu.Lock()
	r.sessions[syncID] = events
	r.mu.Unlock()
	disposeReason := DisposeError
	defer func() {
		r.mu.Lock()
		delete(r.sessions, syncID)
		r.mu.Unlock()
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), disposeAckTimeout+time.Second)
		defer cancel()
		reqID := r.Socket.NextReqID(CmdSyncAckDelete)
		_, derr := r.Socket.Request(dctx, CmdSyncAckDelete, reqID, map[string]any{
			"reqId": reqID,
			"data":  map[string]any{"syncId": syncID, "toDevice": 0, "reason": disposeReason},
		}, disposeAckTimeout)
		if derr != nil {
			r.Log.Debug().Err(derr).Msg("Phone sync session dispose was not acknowledged")
		}
	}()

	payload := map[string]any{
		"syncId":     syncID,
		"syncType":   0,
		"ek":         ek.PublicBase64(),
		"ik":         ru.opts.Identity.PublicBase64(),
		"toDevice":   0,
		"tempKey":    ru.opts.TempKey,
		"deviceName": ru.opts.DeviceName,
		"req": map[string]any{
			"type":      reqType,
			"priority":  priority,
			"queries":   queries,
			"batchSize": DefaultBatchSize,
		},
		"ver":    1,
		"ussidx": ru.ussidx,
	}
	ru.ussidx++
	if err := ru.request(ctx, payload); err != nil {
		return nil, err
	}
	log := r.Log.With().Str("sync_id", syncID[:8]).Str("type", reqType).Int("queries", len(queries)).Logger()
	log.Debug().Msg("Phone sync request acknowledged")

	out := &sessionOutput{}
	var record *SessionRecord
	var pending []batchRef
	received := map[int]bool{}
	seenURLs := map[string]bool{}
	total := -1
	usable := false
	lastErr := int64(0)
	nextSynthetic := -1
	var recordDeadline time.Time

	wait := ru.opts.FirstResponseTimeout
	waitErr := ErrNoResponse
	if ru.confirmed {
		wait, waitErr = batchTimeout, ErrBatchTimeout
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	reset := func(d time.Duration, e error) {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(d)
		waitErr = e
	}
	complete := func() bool {
		return total >= 0 && len(received) >= total && len(pending) == 0
	}
	process := func(b batchRef) error {
		blob, err := r.API.Download(ctx, b.url)
		if err != nil {
			return fmt.Errorf("download batch: %w", err)
		}
		frames, err := SplitFrames(blob)
		if err != nil {
			return fmt.Errorf("split batch: %w", err)
		}
		var plaintexts [][]byte
		for _, frame := range frames {
			if b.btype == BatchTypeMetadata {
				rec, plain, _, err := DecryptMetadata(frame, ru.opts.Identity, ek)
				if err != nil {
					return fmt.Errorf("decrypt metadata: %w", err)
				}
				record = rec
				if len(plain) > 0 {
					plaintexts = append(plaintexts, plain)
				}
			} else {
				plain, err := DecryptMessage(frame, record)
				if err != nil {
					return fmt.Errorf("decrypt batch: %w", err)
				}
				plaintexts = append(plaintexts, plain)
			}
		}
		if len(plaintexts) == 0 {
			return nil
		}
		joined, err := JoinPlaintexts(plaintexts, MaxDecompressedBytes)
		if err != nil {
			return err
		}
		if reqType == "conversation" {
			chunk, err := DecodeConversationChunk(joined)
			if err != nil {
				return fmt.Errorf("decode conversations: %w", err)
			}
			out.convs = append(out.convs, chunk.Conversations...)
			return nil
		}
		chunk, err := DecodeMessageChunk(joined)
		if err != nil {
			return fmt.Errorf("decode messages: %w", err)
		}
		for _, p := range chunk.Partitions {
			if out.counts == nil {
				out.counts = make(map[string]int)
			}
			before := out.counts[p.ID]
			out.counts[p.ID] += len(p.Messages)
			if before < fullMessageLimit && out.counts[p.ID] >= fullMessageLimit {
				ru.result.Warnings = append(ru.result.Warnings, "a chat reached the phone transfer limit")
			}
		}
		msgs := ru.normalize(ctx, chunk)
		if ru.opts.OnlyThread != "" {
			for _, m := range msgs {
				if m.ThreadID != ru.opts.OnlyThread {
					return errors.New("phone returned a message outside the requested conversation")
				}
			}
		}
		if len(msgs) > 0 && ru.opts.OnMessages != nil {
			if err := ru.opts.OnMessages(ctx, msgs); err != nil {
				return err
			}
		}
		out.messages += len(msgs)
		ru.result.Messages += len(msgs)
		ru.progress(Progress{Stage: StageReceiving, Conversations: ru.result.Conversations, Messages: ru.result.Messages})
		return nil
	}
	drain := func() error {
		if record == nil {
			return nil
		}
		sort.Slice(pending, func(i, j int) bool { return pending[i].idx < pending[j].idx })
		for len(pending) > 0 {
			b := pending[0]
			pending = pending[1:]
			if err := process(b); err != nil {
				return err
			}
			usable = true
		}
		return nil
	}

	for {
		if complete() {
			disposeReason = DisposeSuccess
			return out, nil
		}
		select {
		case <-ctx.Done():
			disposeReason = DisposeUserCancel
			return out, ctx.Err()
		case <-timer.C:
			if record == nil && len(pending) > 0 && !recordDeadline.IsZero() && time.Now().Before(recordDeadline) {
				reset(time.Until(recordDeadline), ErrBatchTimeout)
				continue
			}
			if total < 0 && usable && waitErr == ErrBatchTimeout && reqType == "message" {
				return out, errUnfinished
			}
			if total >= 0 || (usable && waitErr == ErrBatchTimeout) {
				// The phone skips empty batch indices; finish after a quiet window.
				if usable || out.messages > 0 || len(out.convs) > 0 {
					if len(pending) > 0 {
						return out, ErrBatchTimeout
					}
					ru.result.Warnings = append(ru.result.Warnings, "phone transfer ended without a complete set of batch indices")
					disposeReason = DisposeSuccess
					return out, nil
				}
				if lastErr == 502 {
					disposeReason = DisposeSuccess
					return out, errNoData
				}
			}
			return out, waitErr
		case ev := <-events:
			switch ev.Kind {
			case CtrlWaitingConfirm:
				ru.progress(Progress{Stage: StageWaitingConfirm})
				reset(ru.opts.ConfirmTimeout, ErrConfirmWait)
			case CtrlConfirmed:
				if !ru.confirmed {
					ru.confirmed = true
					ru.progress(Progress{Stage: StageConfirmed})
				}
				reset(batchTimeout, ErrBatchTimeout)
			case CtrlMobileActive:
				reset(batchTimeout, ErrBatchTimeout)
			case CtrlMobileIdle:
				ru.progress(Progress{Stage: StagePhoneIdle})
				reqID := r.Socket.NextReqID(CmdSyncWakeUp)
				if _, err := r.Socket.Request(ctx, CmdSyncWakeUp, reqID, map[string]any{"reqId": reqID, "syncId": syncID, "toDevice": 0}, wakeupAckTimeout); err != nil {
					log.Debug().Err(err).Msg("Phone wakeup was not acknowledged")
				}
				reset(wakeupTimeout, ErrBatchTimeout)
			case CtrlRejected:
				disposeReason = DisposeUserCancel
				return out, ErrRejected
			case CtrlCancelled:
				disposeReason = DisposeUserCancel
				return out, ErrCancelled
			case CtrlMobileBusy:
				return out, ErrPhoneBusy
			case CtrlMobileLowStorage:
				return out, ErrLowStorage
			case CtrlMobileLogout:
				return out, ErrPhoneLogout
			case CtrlBatch:
				if ev.BatchType != BatchTypeMessage && ev.BatchType != BatchTypeMetadata {
					continue
				}
				if seenURLs[ev.URL] {
					if ev.IsLast && total < 0 {
						total = len(received)
					}
					continue
				}
				seenURLs[ev.URL] = true
				idx := ev.Idx
				if !ev.HasIdx {
					idx = nextSynthetic
					nextSynthetic--
				} else if received[idx] {
					continue
				}
				if len(received) >= maxBatchesPerSession {
					return out, errors.New("phone sent too many batches")
				}
				received[idx] = true
				if ev.IsLast {
					if ev.HasIdx {
						total = idx + 1
					} else {
						total = len(received)
					}
				}
				if !ru.confirmed {
					ru.confirmed = true
					ru.progress(Progress{Stage: StageConfirmed})
				}
				b := batchRef{url: ev.URL, btype: ev.BatchType, idx: idx}
				if ev.BatchType == BatchTypeMetadata {
					if err := process(b); err != nil {
						log.Warn().Err(err).Msg("Failed to import phone sync metadata batch")
						return out, err
					}
					usable = true
				} else {
					if record == nil && recordDeadline.IsZero() {
						recordDeadline = time.Now().Add(sessionRecordTimeout)
					}
					pending = append(pending, b)
				}
				if err := drain(); err != nil {
					log.Warn().Err(err).Msg("Failed to import phone sync batch")
					return out, err
				}
				if total >= 0 && !complete() {
					reset(quietGrace, ErrBatchTimeout)
				} else {
					reset(batchTimeout, ErrBatchTimeout)
				}
			case CtrlEmptyDone:
				if ev.HasIdx {
					received[ev.Idx] = true
					total = ev.Idx + 1
				} else {
					total = len(received)
				}
				if !ev.HasIdx || complete() {
					if len(pending) == 0 {
						disposeReason = DisposeSuccess
						return out, nil
					}
				}
				reset(quietGrace, ErrBatchTimeout)
			case CtrlError:
				if ev.Err == 211 || ev.Err == 1034 {
					disposeReason = DisposeOutdated
					return out, ErrV2Unavailable
				}
				lastErr = ev.Err
				if ev.HasIdx {
					if received[ev.Idx] && (!ev.IsLast || total >= 0) {
						continue
					}
					received[ev.Idx] = true
					if ev.IsLast {
						total = ev.Idx + 1
					}
				} else if ev.IsLast {
					total = len(received)
				}
				hasData := usable || len(pending) > 0
				switch {
				case complete() && hasData:
					disposeReason = DisposeSuccess
					return out, nil
				case !ev.IsLast || ev.HasIdx:
					reset(batchTimeout, ErrBatchTimeout)
				case hasData:
					disposeReason = DisposeSuccess
					return out, nil
				case ev.Err == 502:
					disposeReason = DisposeSuccess
					return out, errNoData
				default:
					return out, fmt.Errorf("phone reported sync error %d: %s", ev.Err, ev.Message)
				}
			}
		}
	}
}

// request sends cmd 590, waiting for the socket across short reconnects.
func (ru *run) request(ctx context.Context, payload map[string]any) error {
	s := ru.r.Socket
	transportRetries, timeoutRetries := 0, 0
	for {
		reqID := s.NextReqID(CmdSyncRequest)
		_, err := s.Request(ctx, CmdSyncRequest, reqID, map[string]any{"reqId": reqID, "data": payload}, requestAckTimeout)
		if err == nil {
			return nil
		}
		var se *ServerError
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &se):
			if se.Code == 211 || se.Code == 1034 {
				return ErrV2Unavailable
			}
			return err
		case (errors.Is(err, ErrNotConnected) || errors.Is(err, ErrSocketClosed)) && transportRetries < 3:
			transportRetries++
			wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			werr := s.WaitConnected(wctx)
			cancel()
			if werr != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			time.Sleep(250 * time.Millisecond)
		case strings.Contains(err.Error(), "timed out") && timeoutRetries < 1:
			timeoutRetries++
			time.Sleep(time.Second)
		default:
			return fmt.Errorf("send phone sync request: %w", err)
		}
	}
}

func transcodeImageURL(u string) string {
	u = strings.TrimSpace(u)
	if u == "" || strings.Contains(u, "e2ee_session") {
		return u
	}
	base, suffix := u, ""
	if i := strings.IndexAny(u, "?#"); i >= 0 {
		base, suffix = u[:i], u[i:]
	}
	if !strings.HasSuffix(strings.ToLower(base), ".jxl") || !strings.Contains(base, "/jxl/") {
		return u
	}
	base = strings.Replace(base, "/jxl/", "/jpg/", 1)
	return base[:len(base)-4] + ".jpg" + suffix
}

// normalize converts one decoded chunk into bridge messages. Senders are
// routed by their own ids; a message whose chat or sender cannot be resolved
// is dropped rather than guessed.
func (ru *run) normalize(ctx context.Context, chunk *MessageChunk) []SyncedMessage {
	var ids, mentioned []string
	for _, p := range chunk.Partitions {
		bare, _ := bareConvID(p.ID)
		ids = append(ids, bare)
		for _, m := range p.Messages {
			ids = append(ids, strings.TrimSpace(m.SenderID))
			if m.Meta != nil {
				for _, mention := range m.Meta.Mentions {
					mentioned = append(mentioned, strings.TrimSpace(mention.UID))
				}
			}
		}
	}
	ru.resolveIDs(ctx, ids)
	// Separate, so that a bad mention can't cost a sender its lookup.
	ru.resolveIDs(ctx, mentioned)
	var out []SyncedMessage
	for _, p := range chunk.Partitions {
		bare, group := bareConvID(p.ID)
		localID := ru.local(bare)
		if !isDigits(localID) || localID == "0" {
			ru.result.Drops.UnresolvedThread += len(p.Messages)
			ru.result.Dropped += len(p.Messages)
			continue
		}
		for _, m := range p.Messages {
			msg, reason := ru.normalizeMessage(m, localID, group)
			if reason != keep {
				ru.countDrop(reason, 1)
				continue
			}
			// Stickers use their catalog ID and normally have no URL.
			if msg.MediaMissing && !(msg.Kind == "sticker" && msg.StickerID > 0 && msg.StickerCatID >= 0) {
				ru.result.MissingMedia++
			}
			out = append(out, msg)
		}
	}
	return out
}

// normalizeMessage maps one message of the chat localID (the resolved
// numeric peer or group id). It returns a drop reason instead of guessing a
// sender it cannot map.
func (ru *run) normalizeMessage(m Message, localID string, group bool) (SyncedMessage, dropReason) {
	if m.MsgType == 36 || m.MsgType == 33 {
		// Recalls and deletions have no content to backfill.
		return SyncedMessage{}, dropRecalled
	}
	msgID := strings.TrimSpace(m.GlobalID)
	if msgID == "" || msgID == "0" || strings.HasPrefix(msgID, "-") {
		if m.ClientID == 0 {
			return SyncedMessage{}, dropNoID
		}
		msgID = strconv.FormatUint(m.ClientID, 10)
	}
	rawSender := strings.TrimSpace(m.SenderID)
	sender := ru.local(rawSender)
	out := SyncedMessage{
		ThreadID:  ConversationID(localID, group),
		IsGroup:   group,
		MsgID:     msgID,
		CliMsgID:  strconv.FormatUint(m.ClientID, 10),
		MsgType:   m.MsgType,
		Timestamp: int64(m.Timestamp),
	}
	if group {
		out.GroupID = localID
	}
	if m.Meta != nil && m.Meta.Quote != nil {
		out.ReplyText = m.Meta.Quote.Msg
		if quoted := strings.TrimSpace(m.Meta.Quote.GlobalMsgID); quoted != "0" && isDigits(quoted) {
			out.ReplyTo = quoted
		}
	}
	switch {
	case sender == "0" || (ru.opts.UIN != "" && sender == ru.opts.UIN):
		out.FromSelf, out.SenderID = true, ru.opts.UIN
	case !group && sender == localID:
		out.SenderID = localID
	case group && isDigits(sender):
		out.SenderID = sender
	case rawSender != "" && !isDigits(sender):
		// A global id that gid/decrypt did not map: the sender is unknown.
		return SyncedMessage{}, dropUnresolvedSender
	default:
		return SyncedMessage{}, dropUnknownSender
	}
	if out.Timestamp <= 0 {
		return SyncedMessage{}, dropNoTimestamp
	}
	var a *Attach
	if m.Meta != nil && len(m.Meta.Attachs) > 0 {
		a = &m.Meta.Attachs[0]
	}
	att := func() Attach {
		if a == nil {
			return Attach{}
		}
		return *a
	}()
	caption := strings.TrimSpace(att.Title)
	if caption == "" {
		caption = strings.TrimSpace(att.Description)
	}
	switch m.MsgType {
	case 0:
		out.Kind, out.Text = "text", m.Content
		if out.Text == "" {
			out.Text = att.Title
		}
	case 2, 3, 4, 31, 23:
		out.Kind, out.MediaURL, out.Text = "photo", transcodeImageURL(att.Href), caption
		out.ThumbURL = transcodeImageURL(att.Thumb)
		if m.MsgType == 23 {
			out.Kind = "gif"
		}
	case 6:
		out.Kind, out.MediaURL = "voice", strings.TrimSpace(att.Href)
	case 19, 25:
		out.Kind, out.MediaURL, out.Text = "video", strings.TrimSpace(att.Href), caption
		out.ThumbURL = transcodeImageURL(att.Thumb)
	case 22:
		out.Kind, out.MediaURL, out.FileName = "file", strings.TrimSpace(att.Href), strings.TrimSpace(att.Title)
	case 10:
		// Stickers carry no href on purpose; the image comes from
		// sticker_detail keyed by catId + id, which this package does not
		// call.
		out.Kind = "sticker"
		out.StickerCatID, out.StickerID = att.CatID, att.ID
	case 12:
		if isCallAttach(att, m.Content) {
			out.Kind, out.Text = "call", callText(att, m.Content, out.FromSelf)
		} else {
			out.Kind, out.Text, out.MediaURL = "link", caption, att.Href
		}
	case 18:
		out.Kind, out.Text, out.MediaURL = "location", caption, att.Href
	case 26:
		out.Kind, out.Text = pollActivity(att, m.Content)
		if out.Text == "" {
			out.Kind, out.Text = "poll", caption
		}
	case 20:
		out.Kind, out.Text = "system", m.Content
		if out.Text == "" {
			out.Text = caption
		}
	case 15, 21, 24, 53:
		out.Kind, out.Text, out.MediaURL = "link", caption, att.Href
		if (m.MsgType == 24 || m.MsgType == 53) && caption == "" && att.Href == "" {
			text := previewText(m.Content)
			if text == "" {
				text = cardText(att)
			}
			if text == "" && m.MsgType == 24 {
				text = phoneCardPreview(m.Content, att.Params)
			}
			if text != "" {
				out.Kind, out.Text = "system", text
			}
		}
	case 29, 32, 35:
		out.Kind, out.Text = "system", phoneActivity(m, att)
		if out.Text == "" {
			out.Kind, out.Text = "unsupported", fmt.Sprintf("message type %d", m.MsgType)
		}
	default:
		out.Kind, out.Text = "unsupported", fmt.Sprintf("message type %d", m.MsgType)
	}
	switch out.Kind {
	case "photo", "gif", "video", "voice", "file", "sticker":
		// Keep media rows even without a URL (expired or not in the batch,
		// or a sticker); the consumer renews or looks them up.
		out.MediaMissing = out.MediaURL == ""
	default:
		if out.Text == "" && out.MediaURL == "" {
			out.Kind, out.Text = "unsupported", fmt.Sprintf("empty message type %d", m.MsgType)
		}
	}
	if group && m.Meta != nil && (out.Kind == "text" || out.Kind == "photo") {
		out.Mentions = ru.mentions(m.Meta.Mentions)
	}
	return out, keep
}

// mentions resolves the mentioned users. One that can't be resolved is left
// out, which leaves the name in the text.
func (ru *run) mentions(raw []Mention) []zalolib.Mention {
	var out []zalolib.Mention
	for _, m := range raw {
		mention := zalolib.Mention{Pos: int(m.Pos), Len: int(m.Len), UID: ru.local(m.UID)}
		if mention.UID == zalolib.MentionAllUID || m.Type == zalolib.MentionTypeAll {
			mention.UID, mention.Type = zalolib.MentionAllUID, zalolib.MentionTypeAll
		} else if !isDigits(mention.UID) {
			continue
		}
		out = append(out, mention)
	}
	return out
}

func isCallAttach(a Attach, content string) bool {
	switch strings.TrimSpace(a.Action) {
	case "recommened.calltime", "recommened.misscall", "recommened.calling", "recommened.receivecall",
		"recommended.calltime", "recommended.misscall", "recommended.calling", "recommended.receivecall":
		return true
	}
	if strings.TrimSpace(a.Title) == "sendBubbleMessage" {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(a.Description), "Cuộc gọi") && (strings.TrimSpace(content) == "" || strings.Contains(content, ":"))
}

func callText(a Attach, content string, outgoing bool) string {
	video := strings.Contains(strings.ToLower(a.Description), "video") || strings.Contains(a.Params, `"calltype":1`)
	kind := "Voice call"
	if video {
		kind = "Video call"
	}
	missed := strings.Contains(a.Action, "misscall")
	switch {
	case missed:
		return "📞 Missed " + strings.ToLower(kind)
	case strings.TrimSpace(content) != "":
		return "📞 " + kind + " (" + strings.TrimSpace(content) + ")"
	case outgoing:
		return "📞 Outgoing " + strings.ToLower(kind)
	default:
		return "📞 Incoming " + strings.ToLower(kind)
	}
}
