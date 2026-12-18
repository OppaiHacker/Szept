package core

// Attachments and avatars. In the DAG (replicated, signed history)
// only metadata is stored: sha256 of content, mime type, name, size. Actual bytes travel
// separately on demand in chunks over the ctrl channel — the same E2E tunnel
// (WebRTC DTLS + verified signaling) as the rest of the conversation.
//
// Benefits:
//   - chat history remains lightweight (event with video is still ~300 bytes),
//   - recipient verifies hash, so content cannot be tampered with in transit,
//   - anyone without the hash cannot request the file.
//
// Trust in incoming bytes: sha256 must match what
// SIGNED event announced, and mime type must match magic bytes
// (attach.Verify). File name is generated locally.

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"strings"
	"time"

	"szept/internal/attach"
	"szept/internal/event"
	"szept/internal/p2p"
	"szept/internal/store"
)

const (
	blobChunk    = 16 << 10 // after base64 in JSON ~22 kB per message
	maxBlobParts = attach.MaxFileBytes/blobChunk + 2
	sendBufHigh  = 1 << 20 // above this queue size sender pauses
	wantRetry    = 25 * time.Second
	maxServing   = 3 // concurrent transfers per peer
	// asmBudget: total memory ceiling across all assembly buffers. Single
	// assembly holds up to MaxFileBytes, and requests can match count of
	// attachment events sent to us (~300 bytes each).
	asmBudget = 64 << 20
	// senderBudget: one sender's share of asmBudget, so a member who announces
	// fake files and stalls mid-transfer cannot block everyone else's.
	senderBudget = attach.MaxFileBytes + blobChunk
	asmIdle      = 30 * time.Second // assembly that got no part this long is dropped
	asmAlive     = 5 * time.Second  // a part this recent means the transfer is running
)

// blobWant: attachment not yet downloaded.
type blobWant struct {
	chat   []byte
	mime   string
	size   int64
	author []byte // sender — queried first
	peer   []byte // the one peer last asked; parts are taken only from them
	asked  time.Time
}

// blobAsm: chunks being assembled.
type blobAsm struct {
	parts [][]byte
	got   int
	bytes int
	from  string // sender charged for this buffer
	last  time.Time
}

// ---- sending ----

// SendFile validates a file, stores its content locally and announces it in chat.
// Recipients request bytes when they receive the event.
//
// Files above attach.PreviewMax do not auto-replicate: sender creates
// a thumbnail and only the thumbnail is broadcast. Full bytes remain with holders
// and travel only upon tapping "download" (see FetchBlob).
func (c *Core) SendFile(chat []byte, name string, data []byte, caption string) error {
	c.markActive(chat)
	meta, err := attach.Check(data, name)
	if err != nil {
		return err
	}
	hash, err := c.St.PutBlob(data)
	if err != nil {
		return err
	}
	body := event.Body{
		Blob: hash, Mime: meta.Mime, Name: meta.Name, Size: meta.Size,
		W: meta.W, H: meta.H, Text: caption, TS: time.Now().Unix(),
	}
	if meta.Size > attach.PreviewMax {
		if prev, _, _, err := attach.Preview(data, meta.Mime); err == nil {
			if ph, err := c.St.PutBlob(prev); err == nil {
				body.Prev, body.PrevMime = ph, "image/jpeg"
			}
		}
	}
	_, err = c.appendEvent(chat, event.KindFile, body)
	return err
}

// SendFilePath: convenient wrapper for UI — reads file from disk with size limit.
func (c *Core) SendFilePath(chat []byte, path string, caption string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Size() > attach.MaxFileBytes {
		return fmt.Errorf("plik ma %s — limit to %s",
			attach.HumanSize(fi.Size()), attach.HumanSize(attach.MaxFileBytes))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return c.SendFile(chat, fi.Name(), data, caption)
}

// SaveAttachment saves downloaded attachment in directory dir and returns path.
// Name and extension derive from detected type, not wire metadata —
// file never lands on disk as .sh or .exe.
func (c *Core) SaveAttachment(hash []byte, name, dir string) (string, error) {
	data, ok := c.St.GetBlob(hash)
	if !ok {
		return "", errors.New("załącznik jeszcze się nie pobrał")
	}
	safe := attach.SafeName(name, attach.SniffAny(data))
	ext := filepath.Ext(safe)
	base := strings.TrimSuffix(safe, ext)
	path := filepath.Join(dir, safe)
	// O_EXCL instead of Stat+WriteFile: in shared dir (e.g. /tmp) someone
	// could place a symlink under predictable name overwriting arbitrary file.
	// O_EXCL does not follow symlinks — we take the next available name.
	for i := 1; ; i++ {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, werr := f.Write(data)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			return path, werr
		}
		if !os.IsExist(err) || i >= 100 {
			return "", err
		}
		path = filepath.Join(dir, fmt.Sprintf("%s-%d%s", base, i, ext))
	}
}

// TempDir returns a private scratch directory for attachments a user opens in
// an external viewer. It lives in the account's data dir (0700), not the shared
// os.TempDir(), and is wiped at Open and Close, so plaintext left by a crash or
// a killed process is gone on the next start. The store lock means only one
// process owns a data dir, so the wipe never hits a live session.
func (c *Core) TempDir() string {
	d := c.tempPath()
	if os.MkdirAll(d, 0o700) != nil {
		return os.TempDir() // no scratch space: better a shared dir than none
	}
	return d
}

func (c *Core) tempPath() string { return filepath.Join(c.Cfg.DataDir, "tmp") }

func (c *Core) cleanTempDir() { os.RemoveAll(c.tempPath()) }

// BlobBytes returns attachment content if available locally.
func (c *Core) BlobBytes(hash []byte) ([]byte, bool) { return c.St.GetBlob(hash) }

// ---- avatars ----

// SetAvatar normalizes image (re-encoding strips appended payloads),
// stores it and announces it across all active chats. crop is the region the
// user framed; the zero value takes the center of the image.
func (c *Core) SetAvatar(data []byte, crop image.Rectangle) error {
	out, mime, err := attach.Avatar(data, crop)
	if err != nil {
		return err
	}
	hash, err := c.St.PutBlob(out)
	if err != nil {
		return err
	}
	return c.announceAvatar(hash, mime)
}

func (c *Core) SetAvatarPath(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.Size() > attach.MaxAvatarBytes {
		return fmt.Errorf("obrazek ma %s — limit to %s",
			attach.HumanSize(fi.Size()), attach.HumanSize(attach.MaxAvatarBytes))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return c.SetAvatar(data, image.Rectangle{})
}

// ClearAvatar removes avatar (locally and for peers).
func (c *Core) ClearAvatar() error { return c.announceAvatar(nil, "") }

func (c *Core) announceAvatar(hash []byte, mime string) error {
	card, _ := c.St.Profile(c.ID.Pub)
	card.Blob, card.Mime, card.AvatarTS = hash, mime, nextNS(card.AvatarTS)
	if err := c.St.PutProfile(c.ID.Pub, card); err != nil {
		return err
	}
	// one event per chat — avatar is part of signed history, visible
	// to future joiners or currently offline peers
	var lastErr error
	for idStr := range c.chatIDs() {
		chat := []byte(idStr)
		st, err := c.ChatState(chat)
		if err != nil || !st.IsMember(c.ID.Pub) {
			continue
		}
		if _, err := c.appendEvent(chat, event.KindAvatar,
			event.Body{Blob: hash, Mime: mime, TS: time.Now().Unix(), NS: card.AvatarTS}); err != nil {
			lastErr = err
		}
	}
	c.Notify()
	return lastErr
}

// AvatarOf returns avatar bytes, mime type and content hash; nil if not yet available.
// Hash serves as UI cache key — image update changes hash.
func (c *Core) AvatarOf(pub []byte) (data []byte, mime string, hash []byte) {
	a, ok := c.St.Profile(pub)
	if !ok {
		return nil, "", nil
	}
	data, ok = c.St.GetBlob(a.Blob)
	if !ok {
		return nil, "", nil
	}
	return data, a.Mime, a.Blob
}

// ---- profile card: status, description, banner ----

// MaxStatus / MaxBio: ceilings on network-provided profile text.
const (
	MaxStatus = MaxName
	MaxBio    = event.MaxBio
)

// SetStatus sets the short line under the name ("" clears it).
func (c *Core) SetStatus(text string) error {
	text = safeName(strings.TrimSpace(text))
	if len(text) > MaxStatus {
		return fmt.Errorf("status może mieć najwyżej %d znaków", MaxStatus)
	}
	return c.editCard(func(p *store.ProfileMeta) { p.Status = text })
}

// SetBio sets the longer description on the profile ("" clears it).
func (c *Core) SetBio(text string) error {
	text = safeBio(strings.TrimSpace(text))
	if len(text) > MaxBio {
		return fmt.Errorf("opis może mieć najwyżej %d znaków", MaxBio)
	}
	return c.editCard(func(p *store.ProfileMeta) { p.Bio = text })
}

// SetStyle sets the profile effects (see event.SafeStyle; "" clears them).
func (c *Core) SetStyle(s string) error {
	s = event.SafeStyle(s)
	return c.editCard(func(p *store.ProfileMeta) { p.Style = s })
}

// StyleOf returns someone's profile effects ("" when unknown or none).
func (c *Core) StyleOf(pub []byte) string {
	card, _ := c.St.Profile(pub)
	return card.Style
}

// SetBanner normalizes the wide image, stores it and announces it. crop is the
// region the user framed; the zero value takes the center of the image.
func (c *Core) SetBanner(data []byte, crop image.Rectangle) error {
	out, mime, err := attach.Banner(data, crop)
	if err != nil {
		return err
	}
	hash, err := c.St.PutBlob(out)
	if err != nil {
		return err
	}
	return c.editCard(func(p *store.ProfileMeta) { p.Banner, p.BannerMime = hash, mime })
}

// ClearBanner removes the banner (locally and for peers).
func (c *Core) ClearBanner() error {
	return c.editCard(func(p *store.ProfileMeta) { p.Banner, p.BannerMime = nil, "" })
}

// editCard: mutate own card in the index, then announce the whole card.
// One event kind carries status, description and banner together, so a peer
// missing earlier events still ends up with a consistent profile.
func (c *Core) editCard(f func(*store.ProfileMeta)) error {
	card, _ := c.St.Profile(c.ID.Pub)
	f(&card)
	card.CardTS = nextNS(card.CardTS)
	if err := c.St.PutProfile(c.ID.Pub, card); err != nil {
		return err
	}
	var lastErr error
	for idStr := range c.chatIDs() {
		chat := []byte(idStr)
		if st, err := c.ChatState(chat); err != nil || !st.IsMember(c.ID.Pub) {
			continue
		}
		if _, err := c.appendEvent(chat, event.KindProfile, cardBody(card)); err != nil {
			lastErr = err
		}
	}
	c.Notify()
	return lastErr
}

// cardBody carries the card's own stamp, so re-announcing an unchanged card
// (announceProfile) never makes it look newer than it is.
func cardBody(card store.ProfileMeta) event.Body {
	return event.Body{Text: card.Status, Bio: card.Bio, Style: card.Style,
		Blob: card.Banner, Mime: card.BannerMime, TS: time.Now().Unix(), NS: card.CardTS}
}

// nextNS: stamp for our own next profile change. Always above the previous
// one, so a clock that went backwards cannot make a new change lose to an old.
func nextNS(prev int64) int64 { return max(time.Now().UnixNano(), prev+1) }

// maxSkew: how far ahead of our clock a peer's profile stamp may be. Without
// a cap one event dated years ahead would freeze that profile for good.
const maxSkew = time.Hour

// profileNS: when the author made this avatar or card event; events from
// before the NS field carry seconds only.
func profileNS(b event.Body) int64 {
	if b.NS != 0 {
		return b.NS
	}
	return b.TS * int64(time.Second)
}

// StatusOf returns someone's status line and description (empty when unknown).
func (c *Core) StatusOf(pub []byte) (status, bio string) {
	card, ok := c.St.Profile(pub)
	if !ok {
		return "", ""
	}
	return card.Status, card.Bio
}

// BannerOf returns banner bytes, mime type and content hash (nil when absent
// or not downloaded yet).
func (c *Core) BannerOf(pub []byte) (data []byte, mime string, hash []byte) {
	card, ok := c.St.Profile(pub)
	if !ok {
		return nil, "", nil
	}
	data, ok = c.St.GetBlob(card.Banner)
	if !ok {
		return nil, "", nil
	}
	return data, card.BannerMime, card.Banner
}

// ---- server look: icon, banner, decoration ----

// SetServerImage sets a group's icon (banner false) or banner from raw image
// bytes; nil data clears it. Owner only, like the name.
func (c *Core) SetServerImage(chat, data []byte, crop image.Rectangle, banner bool) error {
	var hash []byte
	var mime string
	if data != nil {
		norm := attach.Avatar
		if banner {
			norm = attach.Banner
		}
		out, m, err := norm(data, crop)
		if err != nil {
			return err
		}
		if hash, err = c.St.PutBlob(out); err != nil {
			return err
		}
		mime = m
	}
	return c.editServer(chat, func(b *event.Body) {
		if banner {
			b.Prev, b.PrevMime = hash, mime
		} else {
			b.Blob, b.Mime = hash, mime
		}
	})
}

// SetServerStyle sets a group's decoration (see event.SafeStyle).
func (c *Core) SetServerStyle(chat []byte, s string) error {
	return c.editServer(chat, func(b *event.Body) { b.Style = event.SafeStyle(s) })
}

// editServer re-announces the whole look with one part changed.
func (c *Core) editServer(chat []byte, f func(*event.Body)) error {
	st, err := c.ChatState(chat)
	if err != nil {
		return err
	}
	if !bytes.Equal(st.Owner, c.ID.Pub) {
		return errors.New("tylko właściciel może zmienić wygląd serwera")
	}
	b := event.Body{Blob: st.Icon, Mime: st.IconMime, Prev: st.Banner, PrevMime: st.BannerMime,
		Style: st.Style, TS: time.Now().Unix()}
	f(&b)
	_, err = c.appendEvent(chat, event.KindServer, b)
	return err
}

// ---- want registry ----

// blobKind: event kinds whose body points at bytes we may need to fetch.
func blobKind(kind string) bool {
	return kind == event.KindFile || kind == event.KindAvatar || kind == event.KindProfile || kind == event.KindServer
}

// noteAttachment: after ingesting attachment event we decrypt it to
// read content hash and queue missing bytes.
func (c *Core) noteAttachment(chat []byte, e *event.Event) {
	// Open, not the content key alone: someone who joined without history
	// holds only member keys for earlier epochs, and the server look, avatars
	// and profiles set back then are sealed with those
	keys, mkeys, err := c.chatKeys(chat)
	if err != nil {
		return
	}
	b, ok := e.Open(keys, mkeys)
	if !ok {
		return
	}
	// remember which chat we hold these bytes through — serveBlob checks it
	// before handing anything over. Only our own sends here; downloads are noted
	// in handleBlobPart. Indexing someone else's announce let any member of a
	// shared chat re-announce a hash we hold from another chat and pull it.
	if bytes.Equal(e.Author, c.ID.Pub) {
		for _, h := range [][]byte{b.Blob, b.Prev} {
			if len(h) == sha256.Size {
				c.St.NoteBlobChat(chat, h)
			}
		}
	}
	// profile index: friend list and member column do not need to traverse DAG.
	// Text arrives from the network, so it is cleansed here, once, before storage.
	if e.Kind == event.KindAvatar || e.Kind == event.KindProfile {
		// The same profile is announced into every chat, and chats are scanned
		// in map order, so only a newer event may replace the indexed one.
		card, _ := c.St.Profile(e.Author)
		ns := profileNS(b)
		// a stamp from the future is ignored until our clock gets there (next rescan)
		future := ns > time.Now().Add(maxSkew).UnixNano() && !bytes.Equal(e.Author, c.ID.Pub)
		switch {
		case future:
		case e.Kind == event.KindAvatar && ns >= card.AvatarTS:
			card.Blob, card.Mime, card.AvatarTS = b.Blob, b.Mime, ns
			c.St.PutProfile(e.Author, card)
		case e.Kind == event.KindProfile && ns >= card.CardTS:
			card.Status, card.Bio, card.Style = safeName(b.Text), safeBio(b.Bio), event.SafeStyle(b.Style)
			card.Banner, card.BannerMime, card.CardTS = b.Blob, b.Mime, ns
			c.St.PutProfile(e.Author, card)
		}
	}
	// server look: icon and banner, both small; only the owner's count
	if e.Kind == event.KindServer {
		if st, err := c.ChatState(chat); err == nil && bytes.Equal(e.Author, st.Owner) {
			if len(b.Blob) == sha256.Size {
				c.wantBlob(chat, b.Blob, b.Mime, 0, e.Author)
			}
			if len(b.Prev) == sha256.Size {
				c.wantBlob(chat, b.Prev, b.PrevMime, 0, e.Author)
			}
		}
		return
	}
	// large file: download thumbnail only, full bytes on explicit request
	if len(b.Prev) == sha256.Size {
		c.wantBlob(chat, b.Prev, b.PrevMime, 0, e.Author)
		return
	}
	if len(b.Blob) != sha256.Size || b.Size > attach.MaxFileBytes {
		return
	}
	if e.Kind == event.KindFile && b.Size > attach.PreviewMax {
		return // large file without preview (video, archive) — on request only
	}
	c.wantBlob(chat, b.Blob, b.Mime, b.Size, e.Author)
}

// FetchBlob: manual "download full file". Registers request and asks immediately,
// without delay — user just clicked button.
func (c *Core) FetchBlob(chat, hash []byte, mime string, size int64, author []byte) {
	if len(hash) != sha256.Size || c.St.HasBlob(hash) {
		return
	}
	c.wantBlob(chat, hash, mime, size, author)
	c.mu.Lock()
	if w := c.wants[string(hash)]; w != nil {
		w.asked = time.Time{}
	}
	c.mu.Unlock()
	c.askBlob(hash)
}

// Fetching: whether this blob is currently queued (UI shows "downloading...").
func (c *Core) Fetching(hash []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wants[string(hash)] != nil
}

// wantBlob registers missing blob and requests content immediately.
func (c *Core) wantBlob(chat, hash []byte, mime string, size int64, author []byte) {
	if c.St.HasBlob(hash) {
		return
	}
	c.mu.Lock()
	if _, dup := c.wants[string(hash)]; dup {
		c.mu.Unlock()
		return
	}
	c.wants[string(hash)] = &blobWant{
		chat: bytes.Clone(chat), mime: mime, size: size, author: bytes.Clone(author),
	}
	c.mu.Unlock()
	c.askBlob(hash)
}

// askBlob asks one peer for content: first the author, then any online chat member.
// One at a time — files can be tens of MBs.
func (c *Core) askBlob(hash []byte) {
	c.mu.Lock()
	w := c.wants[string(hash)]
	if w == nil || time.Since(w.asked) < wantRetry {
		c.mu.Unlock()
		return
	}
	a := c.incoming[string(hash)]
	if a != nil && time.Since(a.last) < asmAlive {
		c.mu.Unlock()
		return // parts are still flowing; asking again would send them twice
	}
	w.asked = time.Now()
	chat, author := w.chat, w.author
	// resume: a half-assembled file asks only for the parts it still lacks
	var need []int
	if a != nil {
		for i, part := range a.parts {
			if part == nil {
				need = append(need, i)
			}
		}
	}
	c.mu.Unlock()

	st, err := c.ChatState(chat)
	if err != nil {
		return
	}
	var target *p2p.Peer
	if len(author) > 0 && !bytes.Equal(author, c.ID.Pub) && st.IsMember(author) {
		target = c.P2P.Peer(author)
	}
	if target == nil {
		for _, m := range st.Members {
			if m.Removed || bytes.Equal(m.Pub, c.ID.Pub) {
				continue
			}
			if p := c.P2P.Peer(m.Pub); p != nil {
				target = p
				break
			}
		}
	}
	if target != nil {
		c.mu.Lock()
		w.peer = bytes.Clone(target.Pub)
		c.mu.Unlock()
		target.SendCtrl(Ctrl{T: "blobreq", Chat: chat, Blob: hash, Need: need})
	}
}

// retryWants: retrying after online peer set changes. force skips
// delay — used when someone just connected.
func (c *Core) retryWants(force bool) {
	c.mu.Lock()
	var hashes [][]byte
	for h, w := range c.wants {
		if force {
			w.asked = time.Time{}
		}
		hashes = append(hashes, []byte(h))
	}
	// drop stuck assembly buffers
	for h, a := range c.incoming {
		if time.Since(a.last) > asmIdle {
			delete(c.incoming, h)
		}
	}
	c.mu.Unlock()
	for _, h := range hashes {
		c.askBlob(h)
	}
}

// rescanAttachments rebuilds missing list on startup (registry is in-memory)
// and updates avatar index.
func (c *Core) rescanAttachments() {
	for idStr := range c.chatIDs() {
		chat := []byte(idStr)
		evs, err := c.St.Events(chat)
		if err != nil {
			continue
		}
		event.SortCanonical(evs) // latest avatar wins
		for _, e := range evs {
			if blobKind(e.Kind) {
				c.noteAttachment(chat, e)
			}
		}
	}
}

// ---- transport ----

// blobBufLimit: how much file data may wait in the send buffer. Small during
// a call, so voice packets do not queue behind it.
func (c *Core) blobBufLimit() uint64 {
	if c.JoinedCall() != nil {
		return 64 << 10 // 64 KB during calls to prevent SCTP queuing on voice packets
	}
	return sendBufHigh // 1 MB otherwise
}

// serveBlob: someone requested an attachment. Two conditions, both required —
// the asker is a member of the chat they name, AND that chat is one the blob was
// announced in. Membership alone was not enough: bBlobs is global, so any shared
// chat used to be a pass to files from every other chat (the hash is guessable
// for a known document, which also made it a confirmation oracle).
func (c *Core) serveBlob(p *p2p.Peer, m Ctrl) {
	st, err := c.ChatState(m.Chat)
	if err != nil || !st.IsMember(p.Pub) {
		return
	}
	if !c.St.BlobInChat(m.Chat, m.Blob) {
		return
	}
	data, ok := c.St.GetBlob(m.Blob)
	if !ok {
		return
	}
	// one peer cannot monopolize link: max maxServing concurrent sends
	c.mu.Lock()
	if c.serving[string(p.Pub)] >= maxServing {
		c.mu.Unlock()
		return
	}
	c.serving[string(p.Pub)]++
	c.mu.Unlock()
	key := string(m.Blob)
	go func() {
		defer func() {
			c.mu.Lock()
			c.serving[string(p.Pub)]--
			delete(c.sendProg, key)
			c.mu.Unlock()
			c.Notify()
		}()
		total := (len(data) + blobChunk - 1) / blobChunk
		idxs := m.Need
		if len(idxs) == 0 {
			idxs = make([]int, total)
			for i := range idxs {
				idxs[i] = i
			}
		}
		for k, idx := range idxs {
			// ponytail: one percent per hash; two peers pulling the same file at
			// once overwrite each other's, keep a map per peer if that matters
			pct := (total - len(idxs) + k + 1) * 100 / total
			c.mu.Lock()
			moved := c.sendProg[key] != pct
			c.sendProg[key] = pct
			c.mu.Unlock()
			if moved {
				c.Notify()
			}
			if idx < 0 || idx >= total {
				continue
			}
			end := (idx + 1) * blobChunk
			if end > len(data) {
				end = len(data)
			}
			// backpressure check: don't push 32 MB at once
			for i := 0; p.BufferedCtrl() > c.blobBufLimit() && i < 500; i++ {
				time.Sleep(20 * time.Millisecond)
			}
			if err := p.SendRaw(blobFrame(m.Chat, m.Blob, idx, total, data[idx*blobChunk:end])); err != nil {
				return
			}
		}
	}()
}

// File parts travel as raw bytes on the ctrl channel instead of base64 inside
// JSON, which cost a third more on links that are often slow and metered.
// Frame: blobTag | len(chat) | chat | blob hash | idx u32 | total u32 | part.
// The tag can never start a JSON message, so onCtrl tells them apart.
const blobTag = 0x01

func blobFrame(chat, hash []byte, idx, total int, part []byte) []byte {
	b := make([]byte, 0, 2+len(chat)+len(hash)+8+len(part))
	b = append(b, blobTag, byte(len(chat)))
	b = append(b, chat...)
	b = append(b, hash...)
	b = binary.BigEndian.AppendUint32(b, uint32(idx))
	b = binary.BigEndian.AppendUint32(b, uint32(total))
	return append(b, part...)
}

func parseBlobFrame(b []byte) (Ctrl, bool) {
	if len(b) < 2 || b[0] != blobTag {
		return Ctrl{}, false
	}
	n := int(b[1])
	b = b[2:]
	if len(b) < n+sha256.Size+8 {
		return Ctrl{}, false
	}
	m := Ctrl{T: "blobpart", Chat: b[:n], Blob: b[n : n+sha256.Size]}
	b = b[n+sha256.Size:]
	m.Idx = int(binary.BigEndian.Uint32(b))
	m.Total = int(binary.BigEndian.Uint32(b[4:]))
	m.Part = b[8:]
	if m.Idx < 0 || m.Total < 0 { // 32-bit int platforms
		return Ctrl{}, false
	}
	return m, true
}

// handleBlobPart assembles chunks only for blobs we requested.
func (c *Core) handleBlobPart(p *p2p.Peer, m Ctrl) {
	if m.Total <= 0 || m.Total > maxBlobParts || m.Idx < 0 || m.Idx >= m.Total ||
		len(m.Part) == 0 || len(m.Part) > blobChunk {
		return
	}
	// parts only from an active member of the chat the blob belongs to: onCtrl
	// gates this on known(), which is any friend — including one who has nothing
	// to do with this conversation
	if st, err := c.ChatState(m.Chat); err != nil || !st.IsMember(p.Pub) {
		return
	}
	key := string(m.Blob)
	c.mu.Lock()
	w := c.wants[key]
	// only from the peer we asked: anyone else could fill the buffer with
	// junk chunks and keep it alive, so the real transfer never completed
	if w == nil || !bytes.Equal(w.chat, m.Chat) || !bytes.Equal(w.peer, p.Pub) {
		c.mu.Unlock()
		return // unrequested
	}
	a := c.incoming[key]
	from := string(p.Pub)
	if a != nil {
		from = a.from
	}
	held, mine := 0, 0
	for _, as := range c.incoming {
		held += as.bytes
		if as.from == from {
			mine += as.bytes
		}
	}
	if held+len(m.Part) > asmBudget || mine+len(m.Part) > senderBudget {
		c.mu.Unlock()
		return // assembly memory budget exhausted
	}
	if a == nil {
		a = &blobAsm{parts: make([][]byte, m.Total), from: from}
		c.incoming[key] = a
	} else if len(a.parts) != m.Total {
		// a contradictory Total is dropped, never acted on: rebuilding the buffer
		// here threw away hundreds of already-fetched chunks on one crafted packet
		c.mu.Unlock()
		return
	}
	// duplicates do not count as progress, or a resend loop keeps it alive
	moved := false
	if a.parts[m.Idx] == nil {
		moved = a.got*100/m.Total != (a.got+1)*100/m.Total
		a.parts[m.Idx] = bytes.Clone(m.Part)
		a.got++
		a.bytes += len(m.Part)
		a.last = time.Now()
	}
	over := a.bytes > attach.MaxFileBytes
	done := a.got == m.Total
	var data []byte
	if done || over {
		delete(c.incoming, key)
		if done && !over {
			data = bytes.Join(a.parts, nil)
		}
	}
	mime := w.mime
	c.mu.Unlock()
	if data == nil {
		if moved {
			c.Notify() // progress ring moved a percent
		}
		return
	}
	// content must strictly match what signed event promised; on a mismatch
	// try another holder right away instead of waiting for wantRetry
	sum := sha256.Sum256(data)
	if !bytes.Equal(sum[:], m.Blob) || attach.Verify(data, mime) != nil {
		c.mu.Lock()
		w.asked = time.Time{}
		c.mu.Unlock()
		return
	}
	if _, err := c.St.PutBlob(data); err != nil {
		return
	}
	c.St.NoteBlobChat(m.Chat, m.Blob)
	c.mu.Lock()
	delete(c.wants, key)
	c.mu.Unlock()
	c.Notify()
	// tell the chat the bytes arrived whole, so the sender sees it: whoever
	// served them may be another member, not the author
	if st, err := c.ChatState(m.Chat); err == nil {
		for _, mb := range st.Members {
			if !mb.Removed && !c.Mine(mb.Pub) {
				if peer := c.P2P.Peer(mb.Pub); peer != nil {
					peer.SendCtrl(Ctrl{T: "blobok", Chat: m.Chat, Blob: m.Blob})
				}
			}
		}
	}
}

// handleBlobOK: a member reports a file arrived and matched its hash. Kept
// only for blobs we hold in that chat, so made-up hashes cannot grow the map.
// In memory, like acks: after a restart the count starts over.
func (c *Core) handleBlobOK(p *p2p.Peer, m Ctrl) {
	if len(m.Blob) != sha256.Size {
		return
	}
	if st, err := c.ChatState(m.Chat); err != nil || !st.IsMember(p.Pub) || !c.St.BlobInChat(m.Chat, m.Blob) {
		return
	}
	c.mu.Lock()
	if c.blobOK[string(m.Blob)] == nil {
		c.blobOK[string(m.Blob)] = map[string]bool{}
	}
	c.blobOK[string(m.Blob)][string(p.Pub)] = true
	c.mu.Unlock()
	c.Notify()
}

// blobGot: how many peers confirmed they hold this blob intact.
func (c *Core) blobGot(hash []byte) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.blobOK[string(hash)])
}

// blobProgress: percent of the transfer running now, download or upload; 0 = none.
func (c *Core) blobProgress(hash []byte) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if a := c.incoming[string(hash)]; a != nil && len(a.parts) > 0 {
		return a.got * 100 / len(a.parts)
	}
	return c.sendProg[string(hash)]
}
