package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"grock/gateway/internal/store"
)

// CompanionSessionID is the fixed, dedicated session that backs the Grock
// Companion chat. It lives in the normal sessions/events/queued_messages
// tables so live streaming, uploads, pagination, steering and notifications
// work natively, but it is hidden from the developer workbench session list.
const CompanionSessionID = "companion_main"

// companionTZ is Asia/Shanghai. A fixed zone avoids depending on the host
// having a tzdata installation available.
var companionTZ = time.FixedZone("Asia/Shanghai", 8*60*60)

// CompanionProfile is the persisted, user-tunable personality/state blob for
// the Companion. It is stored as <DataDir>/companion/profile.json.
type CompanionProfile struct {
	Name                     string `json:"name"`
	AvatarText               string `json:"avatarText"`
	AvatarAccent             string `json:"avatarAccent"`
	Preset                   string `json:"preset"`
	DriverID                 string `json:"driverId"`
	ProactiveEnabled         bool   `json:"proactiveEnabled"`
	ShowInternals            bool   `json:"showInternals"`
	MaxDailyPulses           int    `json:"maxDailyPulses"`
	Mood                     string `json:"mood"`
	NextWakeupAt             string `json:"nextWakeupAt,omitempty"`
	NextWakeupReason         string `json:"nextWakeupReason,omitempty"`
	LastUserActiveAt         string `json:"lastUserActiveAt,omitempty"`
	LastProactiveAt          string `json:"lastProactiveAt,omitempty"`
	UnansweredProactiveCount int    `json:"unansweredProactiveCount"`
	UnreadCount              int    `json:"unreadCount"`
	DailyPulseDate           string `json:"dailyPulseDate,omitempty"`
	DailyPulseCount          int    `json:"dailyPulseCount"`
	LastMessagePreview       string `json:"lastMessagePreview,omitempty"`
	LastMessageAt            string `json:"lastMessageAt,omitempty"`
}

// CompanionMindFile is one editable living markdown mind file.
type CompanionMindFile struct {
	Key       string `json:"key"`
	Title     string `json:"title"`
	Filename  string `json:"filename"`
	Content   string `json:"content"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// CompanionPulseLogEntry is one autonomous pulse trace line in pulse_log.jsonl.
type CompanionPulseLogEntry struct {
	Timestamp    string `json:"timestamp"`
	Outcome      string `json:"outcome"`
	Preview      string `json:"preview,omitempty"`
	Mood         string `json:"mood,omitempty"`
	NextWakeupAt string `json:"nextWakeupAt,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Trigger      string `json:"trigger"`
}

type companionMindMeta struct {
	Key   string
	File  string
	Title string
}

// companionMindMetaOrder is the canonical order used by the memory API.
var companionMindMetaOrder = []companionMindMeta{
	{Key: "soul", File: "SOUL.md", Title: "灵魂 · SOUL"},
	{Key: "user", File: "USER.md", Title: "用户 · USER"},
	{Key: "memory", File: "MEMORY.md", Title: "记忆 · MEMORY"},
	{Key: "mood", File: "MOOD.md", Title: "心境 · MOOD"},
	{Key: "knowledge", File: "KNOWLEDGE.md", Title: "知识 · KNOWLEDGE"},
	{Key: "lessons", File: "LESSONS.md", Title: "反思 · LESSONS"},
}

func companionMindMetaByKey(key string) (companionMindMeta, bool) {
	key = strings.ToLower(strings.TrimSpace(key))
	for _, m := range companionMindMetaOrder {
		if m.Key == key {
			return m, true
		}
	}
	return companionMindMeta{}, false
}

// companionDir returns the dedicated brain workspace directory. When DataDir
// is empty (e.g. some embedded/test configurations) it falls back to a stable
// temp-dir path.
func (s *Server) companionDir() string {
	if strings.TrimSpace(s.cfg.DataDir) == "" {
		return filepath.Join(os.TempDir(), "grock-companion")
	}
	return filepath.Join(s.cfg.DataDir, "companion")
}

func (s *Server) companionProfilePath() string {
	return filepath.Join(s.companionDir(), "profile.json")
}

func (s *Server) companionPulseLogPath() string {
	return filepath.Join(s.companionDir(), "pulse_log.jsonl")
}

// defaultCompanionProfile returns the product defaults.
func defaultCompanionProfile() CompanionProfile {
	return CompanionProfile{
		Name:             "林澈",
		AvatarText:       "澈",
		AvatarAccent:     "amber",
		Preset:           "friend",
		DriverID:         "agy",
		ProactiveEnabled: true,
		ShowInternals:    false,
		MaxDailyPulses:   12,
	}
}

func validCompanionAccent(v string) bool {
	switch v {
	case "amber", "emerald", "violet", "sky", "rose":
		return true
	}
	return false
}

func validCompanionPreset(v string) bool {
	switch v {
	case "friend", "butler", "curious", "custom":
		return true
	}
	return false
}

// normalizeCompanionProfile fills safe defaults and clamps the safety fuse.
func normalizeCompanionProfile(p *CompanionProfile) {
	if strings.TrimSpace(p.Name) == "" {
		p.Name = "林澈"
	}
	if strings.TrimSpace(p.AvatarText) == "" {
		p.AvatarText = "澈"
	}
	if !validCompanionAccent(p.AvatarAccent) {
		p.AvatarAccent = "amber"
	}
	if !validCompanionPreset(p.Preset) {
		p.Preset = "friend"
	}
	if strings.TrimSpace(p.DriverID) == "" {
		p.DriverID = "agy"
	}
	if p.MaxDailyPulses == 0 {
		p.MaxDailyPulses = 12
	}
	if p.MaxDailyPulses < 1 {
		p.MaxDailyPulses = 1
	}
	if p.MaxDailyPulses > 48 {
		p.MaxDailyPulses = 48
	}
	if p.UnreadCount < 0 {
		p.UnreadCount = 0
	}
	if p.UnansweredProactiveCount < 0 {
		p.UnansweredProactiveCount = 0
	}
}

// loadCompanionProfileLocked reads profile.json without taking the profile
// mutex. Callers must hold s.companionMu.
func (s *Server) loadCompanionProfileLocked() (CompanionProfile, error) {
	p := defaultCompanionProfile()
	raw, err := os.ReadFile(s.companionProfilePath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			normalizeCompanionProfile(&p)
			return p, nil
		}
		return p, err
	}
	if len(strings.TrimSpace(string(raw))) != 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			// A corrupt profile must never brick the companion; fall back to
			// defaults so the API stays available.
			p = defaultCompanionProfile()
		}
	}
	normalizeCompanionProfile(&p)
	return p, nil
}

func (s *Server) saveCompanionProfileLocked(p CompanionProfile) error {
	normalizeCompanionProfile(&p)
	if err := os.MkdirAll(s.companionDir(), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	path := s.companionProfilePath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// loadCompanionProfile returns the current profile, seeding defaults when the
// file does not exist yet.
func (s *Server) loadCompanionProfile() (CompanionProfile, error) {
	s.companionMu.Lock()
	defer s.companionMu.Unlock()
	return s.loadCompanionProfileLocked()
}

// saveCompanionProfile persists the profile with normalization applied.
func (s *Server) saveCompanionProfile(p CompanionProfile) error {
	s.companionMu.Lock()
	defer s.companionMu.Unlock()
	return s.saveCompanionProfileLocked(p)
}

// mutateCompanionProfile applies fn atomically and persists the result.
func (s *Server) mutateCompanionProfile(fn func(*CompanionProfile) error) (CompanionProfile, error) {
	s.companionMu.Lock()
	defer s.companionMu.Unlock()
	p, err := s.loadCompanionProfileLocked()
	if err != nil {
		return p, err
	}
	if fn != nil {
		if err := fn(&p); err != nil {
			return p, err
		}
	}
	if err := s.saveCompanionProfileLocked(p); err != nil {
		return p, err
	}
	return p, nil
}

// ensureCompanionBrain creates the brain directory and seeds profile.json and
// every living markdown file that is missing. Existing files are never
// overwritten (they are the companion's long-term personality/memory).
func (s *Server) ensureCompanionBrain() error {
	dir := s.companionDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	p, err := s.loadCompanionProfile()
	if err != nil {
		return err
	}
	if _, statErr := os.Stat(s.companionProfilePath()); errors.Is(statErr, os.ErrNotExist) {
		if err := s.saveCompanionProfile(p); err != nil {
			return err
		}
	}
	p, _ = s.loadCompanionProfile()
	for _, meta := range companionMindMetaOrder {
		path := filepath.Join(dir, meta.File)
		if _, statErr := os.Stat(path); statErr == nil {
			continue
		}
		if err := os.WriteFile(path, []byte(defaultCompanionMindContent(p.Preset, meta.Key)), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// readCompanionMind reads one mind file, seeding the whole brain first.
func (s *Server) readCompanionMind(key string) (CompanionMindFile, bool, error) {
	meta, ok := companionMindMetaByKey(key)
	if !ok {
		return CompanionMindFile{}, false, nil
	}
	if err := s.ensureCompanionBrain(); err != nil {
		return CompanionMindFile{}, true, err
	}
	path := filepath.Join(s.companionDir(), meta.File)
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			p, _ := s.loadCompanionProfile()
			if werr := os.WriteFile(path, []byte(defaultCompanionMindContent(p.Preset, meta.Key)), 0o644); werr != nil {
				return CompanionMindFile{}, true, werr
			}
			raw, err = os.ReadFile(path)
		}
		if err != nil {
			return CompanionMindFile{}, true, err
		}
	}
	return s.companionMindFileFromBytes(meta, raw), true, nil
}

func (s *Server) companionMindFileFromBytes(meta companionMindMeta, raw []byte) CompanionMindFile {
	updated := ""
	if info, err := os.Stat(filepath.Join(s.companionDir(), meta.File)); err == nil {
		updated = info.ModTime().UTC().Format(time.RFC3339)
	}
	return CompanionMindFile{
		Key:       meta.Key,
		Title:     meta.Title,
		Filename:  meta.File,
		Content:   string(raw),
		UpdatedAt: updated,
	}
}

// readCompanionMindContent is a convenience used by prompt builders.
func (s *Server) readCompanionMindContent(key string) string {
	f, ok, err := s.readCompanionMind(key)
	if err != nil || !ok {
		return ""
	}
	return f.Content
}

// writeCompanionMind saves one editable mind file.
func (s *Server) writeCompanionMind(key, content string) (CompanionMindFile, bool, error) {
	meta, ok := companionMindMetaByKey(key)
	if !ok {
		return CompanionMindFile{}, false, nil
	}
	if err := s.ensureCompanionBrain(); err != nil {
		return CompanionMindFile{}, true, err
	}
	path := filepath.Join(s.companionDir(), meta.File)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return CompanionMindFile{}, true, err
	}
	return s.companionMindFileFromBytes(meta, []byte(content)), true, nil
}

// appendCompanionMoodLine records a one-line mood/reflection into MOOD.md.
func (s *Server) appendCompanionMoodLine(mood string) {
	mood = strings.TrimSpace(mood)
	if mood == "" {
		return
	}
	meta, ok := companionMindMetaByKey("mood")
	if !ok {
		return
	}
	if err := s.ensureCompanionBrain(); err != nil {
		return
	}
	path := filepath.Join(s.companionDir(), meta.File)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	line := fmt.Sprintf("\n- %s · %s\n", companionNow().Format("2006-01-02 15:04"), mood)
	_, _ = f.WriteString(line)
}

// companionNow returns the companion's local wall-clock time.
func companionNow() time.Time { return time.Now().In(companionTZ) }

// todayDate returns the local YYYY-MM-DD used for daily pulse accounting.
func todayDate() string { return companionNow().Format("2006-01-02") }

// appendCompanionPulseLog appends one JSON line to pulse_log.jsonl.
func (s *Server) appendCompanionPulseLog(entry CompanionPulseLogEntry) {
	if err := s.ensureCompanionBrain(); err != nil {
		return
	}
	if entry.Timestamp == "" {
		entry.Timestamp = companionNow().Format(time.RFC3339)
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return
	}
	f, err := os.OpenFile(s.companionPulseLogPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(raw, '\n'))
}

// readCompanionPulseLog returns the most recent entries (newest last).
func (s *Server) readCompanionPulseLog(limit int) []CompanionPulseLogEntry {
	out := []CompanionPulseLogEntry{}
	raw, err := os.ReadFile(s.companionPulseLogPath())
	if err != nil {
		return out
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var e CompanionPulseLogEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		out = append(out, e)
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// ensureCompanionSession makes sure both the brain dir and the fixed
// companion_main session row exist, creating the session (with a native
// driver session when possible) on first use.
func (s *Server) ensureCompanionSession(ctx context.Context) (store.Session, CompanionProfile, error) {
	if err := s.ensureCompanionBrain(); err != nil {
		return store.Session{}, CompanionProfile{}, err
	}
	p, err := s.loadCompanionProfile()
	if err != nil {
		return store.Session{}, CompanionProfile{}, err
	}
	driverID := p.DriverID
	if _, ok := s.registry.Get(driverID); !ok {
		if ids := s.registry.IDs(); len(ids) > 0 {
			driverID = ids[0]
			p.DriverID = driverID
			_ = s.saveCompanionProfile(p)
		}
	}

	sess, err := s.store.GetSession(ctx, CompanionSessionID)
	if err == nil {
		return sess, p, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return store.Session{}, p, err
	}

	var (
		native string
		cfgRaw []byte
	)
	if drv, ok := s.registry.Get(driverID); ok {
		nctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		init, ierr := drv.NewSession(nctx, s.companionDir(), nil)
		cancel()
		if ierr == nil && init != nil && strings.TrimSpace(init.NativeSessionID) != "" {
			native = init.NativeSessionID
			cfgRaw, _ = json.Marshal(sessionConfig{
				Models:        init.Models,
				Modes:         init.Modes,
				ConfigOptions: init.ConfigOptions,
			})
		} else if ierr != nil {
			s.log.Printf("companion: create native session: %v", ierr)
		}
	}

	now := time.Now().UTC()
	sess = store.Session{
		ID:              CompanionSessionID,
		DriverID:        driverID,
		NativeSessionID: native,
		Cwd:             s.companionDir(),
		Title:           p.Name,
		Status:          store.StatusIdle,
		Config:          cfgRaw,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := s.store.CreateSession(ctx, sess); err != nil {
		if existing, gerr := s.store.GetSession(ctx, CompanionSessionID); gerr == nil {
			return existing, p, nil
		}
		return store.Session{}, p, err
	}
	if native != "" {
		s.markNativeLoaded(sess.DriverID, native)
		s.cacheNativeSessionID(sess.DriverID, native, CompanionSessionID)
	}
	return sess, p, nil
}

// ensureCompanionDriverSession guarantees the companion's native driver
// session exists before a turn, creating it lazily if the first attempt (or a
// crashed driver process) left it empty.
func (s *Server) ensureCompanionDriverSession(ctx context.Context, sess store.Session) (store.Session, error) {
	if strings.TrimSpace(sess.NativeSessionID) != "" {
		return sess, nil
	}
	drv, ok := s.registry.Get(sess.DriverID)
	if !ok {
		return sess, fmt.Errorf("companion driver %q is not available", sess.DriverID)
	}
	nctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	init, err := drv.NewSession(nctx, sess.Cwd, nil)
	if err != nil {
		return sess, err
	}
	if init == nil || strings.TrimSpace(init.NativeSessionID) == "" {
		return sess, errors.New("driver returned an empty native session id")
	}
	updated, err := s.store.UpdateNativeSessionID(ctx, CompanionSessionID, init.NativeSessionID)
	if err != nil {
		return sess, err
	}
	s.markNativeLoaded(updated.DriverID, init.NativeSessionID)
	s.cacheNativeSessionID(updated.DriverID, init.NativeSessionID, CompanionSessionID)
	return updated, nil
}

// resetCompanionNativeSession throws away a dead native session id and asks
// the driver for a brand-new one. It is the last-resort self-heal path when a
// driver reports session-not-found and even LoadSession cannot restore it
// (e.g. the agent process lost the session on disk).
func (s *Server) resetCompanionNativeSession(ctx context.Context, sess store.Session) (store.Session, error) {
	if _, err := s.store.UpdateNativeSessionID(ctx, CompanionSessionID, ""); err != nil {
		return sess, err
	}
	sess.NativeSessionID = ""
	s.invalidateCompanionContext()
	return s.ensureCompanionDriverSession(ctx, sess)
}

// noteCompanionUserActivity is called the moment a real user message arrives:
// it stamps activity and clears the friendly unread/unanswered counters.
func (s *Server) noteCompanionUserActivity() {
	now := companionNow().Format(time.RFC3339)
	_, _ = s.mutateCompanionProfile(func(p *CompanionProfile) error {
		p.LastUserActiveAt = now
		p.UnansweredProactiveCount = 0
		p.UnreadCount = 0
		return nil
	})
}

// rolloverCompanionDailyPulses resets the daily counter when the local date
// changes. Returns whether the circuit-breaker allows another pulse.
func (s *Server) rolloverCompanionDailyPulses() (CompanionProfile, bool, error) {
	p, err := s.mutateCompanionProfile(func(p *CompanionProfile) error {
		today := todayDate()
		if p.DailyPulseDate != today {
			p.DailyPulseDate = today
			p.DailyPulseCount = 0
		}
		return nil
	})
	if err != nil {
		return CompanionProfile{}, false, err
	}
	return p, p.DailyPulseCount < p.MaxDailyPulses, nil
}

func (s *Server) incrementCompanionPulseCount() CompanionProfile {
	p, _ := s.mutateCompanionProfile(func(p *CompanionProfile) error {
		today := todayDate()
		if p.DailyPulseDate != today {
			p.DailyPulseDate = today
			p.DailyPulseCount = 0
		}
		p.DailyPulseCount++
		return nil
	})
	return p
}
