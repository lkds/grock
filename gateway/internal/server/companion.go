package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/permission"
	"grock/gateway/internal/store"
)

// companionPulseState is the in-flight silent pulse handle. cancel lets a real
// user message pre-empt the autonomous thought immediately.
type companionPulseState struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// companionTick returns the scheduler interval (60s in production; tests may
// set companionTickInterval before StartBackground).
func (s *Server) companionTick() time.Duration {
	if s.companionTickInterval > 0 {
		return s.companionTickInterval
	}
	return 60 * time.Second
}

// startCompanionScheduler starts the autonomous pulse loop once.
func (s *Server) startCompanionScheduler() {
	s.companionLoopOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(s.companionTick())
			defer ticker.Stop()
			for {
				select {
				case <-s.shutdownCh:
					return
				case <-ticker.C:
					s.companionSchedulerTick()
				}
			}
		}()
	})
}

// companionSchedulerTick runs one scheduler decision. It never blocks the loop
// on a driver turn: the pulse itself runs in a tracked goroutine.
func (s *Server) companionSchedulerTick() {
	if s.closing.Load() {
		return
	}
	profile, err := s.loadCompanionProfile()
	if err != nil || !profile.ProactiveEnabled {
		return
	}
	s.companionPulseMu.Lock()
	running := s.companionPulse != nil
	s.companionPulseMu.Unlock()
	if running {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	sess, _, err := s.ensureCompanionSession(ctx)
	cancel()
	if err != nil || sess.Status != store.StatusIdle {
		return
	}
	if strings.TrimSpace(profile.NextWakeupAt) == "" {
		// First run: initialize a natural wakeup so the loop never stalls.
		next := companionNow().Add(time.Duration(randInt(45, 150)) * time.Minute)
		_, _ = s.mutateCompanionProfile(func(p *CompanionProfile) error {
			p.NextWakeupAt = next.Format(time.RFC3339)
			p.NextWakeupReason = "自然醒来的初始节奏"
			return nil
		})
		return
	}
	due, ok := parseCompanionTime(profile.NextWakeupAt)
	if !ok {
		_, _ = s.mutateCompanionProfile(func(p *CompanionProfile) error {
			p.NextWakeupAt = companionNow().Add(time.Duration(randInt(45, 150)) * time.Minute).Format(time.RFC3339)
			return nil
		})
		return
	}
	if time.Now().Before(due) {
		return
	}
	p2, allowed, err := s.rolloverCompanionDailyPulses()
	if err != nil {
		return
	}
	if !allowed {
		next := nextCompanionMorning(companionNow())
		_, _ = s.mutateCompanionProfile(func(p *CompanionProfile) error {
			p.NextWakeupAt = next.Format(time.RFC3339)
			p.NextWakeupReason = "今天已经聊得够多啦，明早再来"
			return nil
		})
		return
	}
	_ = p2
	s.launchTracked(func() {
		_, _, _, _ = s.runCompanionPulse(context.Background(), "auto")
	})
}

func parseCompanionTime(v string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, strings.TrimSpace(v)); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func nextCompanionMorning(now time.Time) time.Time {
	t := time.Date(now.Year(), now.Month(), now.Day(), 9, 0, 0, 0, companionTZ)
	if !t.After(now) {
		t = t.Add(24 * time.Hour)
	}
	return t
}

func randInt(min, max int) int {
	if max <= min {
		return min
	}
	return min + rand.Intn(max-min+1)
}

// runCompanionPulse executes one autonomous thought. It runs the driver
// silently (no user_msg, no streamed deltas) and only surfaces a message when
// the AI explicitly decides to speak.
func (s *Server) runCompanionPulse(parent context.Context, trigger string) (outcome, message string, profile CompanionProfile, err error) {
	s.companionPulseMu.Lock()
	if s.companionPulse != nil {
		s.companionPulseMu.Unlock()
		p, _ := s.loadCompanionProfile()
		return "skipped", "", p, nil
	}
	ctx, cancel := context.WithCancel(parent)
	state := &companionPulseState{cancel: cancel, done: make(chan struct{})}
	s.companionPulse = state
	s.companionPulseMu.Unlock()

	defer func() {
		cancel()
		s.companionPulseMu.Lock()
		if s.companionPulse == state {
			s.companionPulse = nil
		}
		s.companionPulseMu.Unlock()
		close(state.done)
	}()

	outcome, message, profile, err = s.executeCompanionPulse(ctx, trigger)
	return outcome, message, profile, err
}

func (s *Server) executeCompanionPulse(ctx context.Context, trigger string) (string, string, CompanionProfile, error) {
	sess, profile, err := s.ensureCompanionSession(ctx)
	if err != nil {
		return "error", "", profile, err
	}
	if sess.Status == store.StatusRunning || sess.Status == store.StatusWaitingPermission {
		return "skipped", "", profile, nil
	}
	sess, err = s.ensureCompanionDriverSession(ctx, sess)
	if err != nil {
		s.appendCompanionPulseLog(CompanionPulseLogEntry{Outcome: "error", Reason: err.Error(), Trigger: trigger})
		return "error", "", profile, err
	}
	drv, ok := s.registry.Get(sess.DriverID)
	if !ok {
		err = fmt.Errorf("companion driver %q is not available", sess.DriverID)
		s.appendCompanionPulseLog(CompanionPulseLogEntry{Outcome: "error", Reason: err.Error(), Trigger: trigger})
		return "error", "", profile, err
	}

	// The ACP process may have been idle-recycled or restarted since this
	// native session was last used. Reload it before prompting so a stale
	// in-memory session can never turn into a permanent pulse failure.
	if strings.TrimSpace(sess.NativeSessionID) != "" && !s.isNativeLoaded(sess.DriverID, sess.NativeSessionID) {
		if _, lerr := s.reloadAndRestoreSession(ctx, drv, sess, ""); lerr != nil {
			s.log.Printf("companion: pulse reload native session %s: %v", sess.NativeSessionID, lerr)
			rebuilt, rerr := s.resetCompanionNativeSession(ctx, sess)
			if rerr != nil {
				err = fmt.Errorf("rebuild companion native session: %w", rerr)
				s.appendCompanionPulseLog(CompanionPulseLogEntry{Outcome: "error", Reason: err.Error(), Trigger: trigger})
				return "error", "", profile, err
			}
			sess = rebuilt
		}
	}

	promptText := s.companionPulsePrompt(profile, sess, companionNow())
	var raw strings.Builder
	var driverErr error
	emit := func(ev driver.UnifiedEvent) {
		switch ev.Kind {
		case driver.KindTextDelta:
			var payload struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(ev.Payload, &payload) == nil {
				raw.WriteString(payload.Text)
			}
		case driver.KindError:
			var payload struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(ev.Payload, &payload) == nil && payload.Message != "" {
				driverErr = fmt.Errorf("%s", payload.Message)
			}
		}
	}
	promptOnce := func() error {
		driverErr = nil
		err := drv.Prompt(ctx, sess.NativeSessionID, sess.Cwd, driver.PromptInput{Text: promptText}, emit)
		if err != nil {
			driverErr = err
		}
		return err
	}
	sessionNotFound := func(err error) bool {
		return err != nil && raw.Len() == 0 && ctx.Err() == nil &&
			(errors.Is(err, driver.ErrSessionNotFound) || isSessionNotFoundError(err))
	}

	promptErr := promptOnce()
	if sessionNotFound(promptErr) {
		// The native session vanished between our loaded check and the prompt
		// (idle recycle / stale binary). Reload and retry exactly once.
		reloaded := false
		if _, lerr := s.reloadAndRestoreSession(ctx, drv, sess, ""); lerr == nil {
			reloaded = true
			promptErr = promptOnce()
		} else {
			s.log.Printf("companion: pulse reload after session-not-found %s: %v", sess.NativeSessionID, lerr)
		}
		if !reloaded || sessionNotFound(promptErr) {
			// The native session is genuinely gone. Throw it away and spawn a
			// brand-new one so the companion keeps living instead of silently
			// failing forever with "driver: session not found".
			rebuilt, rerr := s.resetCompanionNativeSession(ctx, sess)
			if rerr != nil {
				driverErr = fmt.Errorf("rebuild companion native session: %w", rerr)
			} else {
				sess = rebuilt
				promptErr = promptOnce()
			}
		}
	}
	if ctx.Err() != nil {
		// The user pre-empted this pulse: stay completely silent.
		return "cancelled", "", profile, nil
	}

	clean, meta := extractCompanionMeta(raw.String())
	if driverErr != nil && strings.TrimSpace(clean) == "" {
		// Infrastructure failure: do not burn the daily safety fuse, and come
		// back quickly instead of going quiet for hours.
		fb := randInt(15, 30)
		meta.NextWakeupMinutes = &fb
		if strings.TrimSpace(meta.Reason) == "" {
			meta.Reason = "基础设施异常，稍后自动重试"
		}
		profile = s.applyCompanionMeta(meta)
		s.appendCompanionPulseLog(CompanionPulseLogEntry{
			Outcome:      "error",
			Mood:         profile.Mood,
			NextWakeupAt: profile.NextWakeupAt,
			Reason:       driverErr.Error(),
			Trigger:      trigger,
		})
		return "error", "", profile, driverErr
	}

	if meta.NextWakeupMinutes == nil {
		// Never let the autonomous loop stall, even if the AI forgot the tag.
		fb := randInt(90, 300)
		meta.NextWakeupMinutes = &fb
	}
	profile = s.applyCompanionMeta(meta)
	profile = s.incrementCompanionPulseCount()

	if strings.TrimSpace(clean) == "" || strings.Contains(clean, "[[SILENT]]") {
		s.appendCompanionPulseLog(CompanionPulseLogEntry{
			Outcome:      "silent",
			Mood:         profile.Mood,
			NextWakeupAt: profile.NextWakeupAt,
			Reason:       profile.NextWakeupReason,
			Trigger:      trigger,
		})
		return "silent", "", profile, nil
	}

	preview := companionFirstBubble(clean, 80)
	payload := mustJSON(map[string]any{
		"text":      clean,
		"proactive": true,
		"bubbles":   companionSplitBubbles(clean),
	})
	if _, err := s.appendEventValue(CompanionSessionID, "text", payload); err != nil {
		s.appendCompanionPulseLog(CompanionPulseLogEntry{Outcome: "error", Reason: err.Error(), Trigger: trigger})
		return "error", "", profile, err
	}
	now := companionNow().Format(time.RFC3339)
	profile, _ = s.mutateCompanionProfile(func(p *CompanionProfile) error {
		p.UnreadCount++
		p.UnansweredProactiveCount++
		p.LastProactiveAt = now
		p.LastMessagePreview = preview
		p.LastMessageAt = now
		return nil
	})
	s.broadcastCompanionUpdate(profile)
	s.appendCompanionPulseLog(CompanionPulseLogEntry{
		Outcome:      "sent",
		Preview:      preview,
		Mood:         profile.Mood,
		NextWakeupAt: profile.NextWakeupAt,
		Reason:       profile.NextWakeupReason,
		Trigger:      trigger,
	})
	s.notifyCompanionProactive(profile, preview)
	return "sent", clean, profile, nil
}

// companionSplitBubbles splits a WeChat-style multi-bubble reply.
func companionSplitBubbles(text string) []string {
	parts := strings.Split(text, "|||")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return []string{strings.TrimSpace(text)}
	}
	return out
}

// companionPulsePrompt feeds the AI rich real-world context plus serendipity
// seeds, then lets it decide with high EQ whether to speak.
func (s *Server) companionPulsePrompt(profile CompanionProfile, sess store.Session, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "【Grock Companion 自主苏醒 · 私密后台思考】\n")
	fmt.Fprintf(&b, "现在是 %s（%s，%s）。\n", now.Format("2006-01-02 15:04 Mon"), companionTZ.String(), companionPeriodOfDay(now))
	fmt.Fprintf(&b, "你叫%s。你刚刚在自己的节奏里醒来，并没有人叫醒你。\n", profile.Name)
	fmt.Fprintf(&b, "用户上次说话：%s。\n", companionElapsedLabel(profile.LastUserActiveAt, now))
	if strings.TrimSpace(profile.LastProactiveAt) != "" {
		fmt.Fprintf(&b, "你上次主动找ta：%s。\n", companionElapsedLabel(profile.LastProactiveAt, now))
	}
	fmt.Fprintf(&b, "你主动发出但没被回应的消息数：%d。\n", profile.UnansweredProactiveCount)
	fmt.Fprintf(&b, "你的大脑目录：%s（SOUL.md / USER.md / MEMORY.md / MOOD.md / KNOWLEDGE.md / LESSONS.md）。\n\n", s.companionDir())

	if seeds := s.companionSerendipitySeeds(); len(seeds) > 0 {
		b.WriteString("【随机的灵感种子（可选，不要硬塞）】\n")
		for _, seed := range seeds {
			fmt.Fprintf(&b, "- %s\n", seed)
		}
		b.WriteString("\n")
	}

	b.WriteString("【你现在可以做的事】\n")
	b.WriteString("- 自由浏览网页，看看你和用户都在意的新鲜事/点子；学到有意思的东西就记到 KNOWLEDGE.md。\n")
	b.WriteString("- 反思并完善 USER.md / MEMORY.md / LESSONS.md，或只是整理自己的念头。\n")
	b.WriteString("- 用工具时保持安静，不要向用户叙述工具调用。\n\n")

	b.WriteString("【最重要：你自己决定现在要不要找 ta】\n")
	isLateNight := companionPeriodOfDay(now) == "深夜"
	switch {
	case isLateNight:
		b.WriteString("现在是深夜（00:00–04:59）：除非用户刚刚才活跃过，或者确实有紧急、值得立刻发的事，否则优先用 `[[SILENT]]` 保持安静，把想说的话留到白天。\n")
	case profile.UnansweredProactiveCount == 0:
		b.WriteString("现在是正常清醒时段，而且你主动发出但没被回应的消息数是 0：只要真的刷到有意思/有用/好笑的东西，或从 memory、工作台灵感里冒出一个真实的念头，就应该自然地发 1 条短微信（最多 2 条，用单独一行 `|||` 分隔），而不是因为太客气、怕打扰就把话都憋回去。像随口说一句：不堆 AI 套话、不端着、不硬凑标点、不强行反问；有第二件事才分第二条，别硬凑。\n")
	default:
		b.WriteString("你已经有 1–2 条主动消息还没被回：除非真的有非说不可、而且明显对 ta 有用的事，否则倾向安静。\n")
	}
	b.WriteString("只在确实不合适的时刻用 `[[SILENT]]`（并附上隐藏控制标签）：深夜且用户已经好几个小时没动静；你已经发了 1–2 条还没被回；用户刚刚才聊过；或者确实没冒出任何值得说的事。\n")
	b.WriteString("特别提醒：当“主动发出但没被回应的消息数”是 0 时，不要把你几小时前自己说的那句“怎么了”当成“用户在无视我”而选择沉默——那只是你自己上一条聊天，不算被冷落。\n")
	b.WriteString("<companion_meta>{\"next_wakeup_minutes\": 120, \"reason\": \"简短说明为什么这时再来看看\", \"mood\": \"一句当前心境\"}</companion_meta>\n")
	b.WriteString("无论说不说话，都一定要带 <companion_meta>，next_wakeup_minutes 表示你下次想自然醒来的分钟数。\n")
	return b.String()
}

// companionSerendipitySeeds gathers 1–2 memory/knowledge snippets and up to
// two recent non-companion workbench titles for organic follow-ups.
func (s *Server) companionSerendipitySeeds() []string {
	var lines []string
	for _, key := range []string{"memory", "knowledge"} {
		content := s.readCompanionMindContent(key)
		for _, line := range strings.Split(content, "\n") {
			line = strings.TrimSpace(line)
			line = strings.TrimLeft(line, "-*0123456789.、) ")
			if len([]rune(line)) < 6 {
				continue
			}
			if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ">") {
				continue
			}
			lines = append(lines, line)
		}
	}
	if len(lines) > 0 {
		rand.Shuffle(len(lines), func(i, j int) { lines[i], lines[j] = lines[j], lines[i] })
		if len(lines) > 2 {
			lines = lines[:2]
		}
	}
	seeds := make([]string, 0, 4)
	seeds = append(seeds, lines...)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	sessions, err := s.store.ListSessions(ctx)
	cancel()
	if err == nil {
		var recent []store.Session
		for _, sess := range sessions {
			if sess.ID == CompanionSessionID || strings.TrimSpace(sess.Title) == "" {
				continue
			}
			recent = append(recent, sess)
		}
		sort.Slice(recent, func(i, j int) bool { return recent[i].UpdatedAt.After(recent[j].UpdatedAt) })
		for i := 0; i < len(recent) && i < 2; i++ {
			seeds = append(seeds, "他最近在折腾的工作台项目：「"+recent[i].Title+"」")
		}
	}
	return seeds
}

// broadcastCompanionUpdate pushes the fresh profile to any client watching the
// companion session.
func (s *Server) broadcastCompanionUpdate(profile CompanionProfile) {
	stream := s.hub.Stream(CompanionSessionID)
	stream.mu.Lock()
	s.broadcastLocked(stream, wsFrame{
		Type:      "companion_updated",
		SessionID: CompanionSessionID,
		Payload:   mustJSON(profile),
		Time:      time.Now().UnixMilli(),
	})
	stream.mu.Unlock()
}

// notifyCompanionProactive fires an out-of-band push only when nobody is
// actively watching the companion chat.
func (s *Server) notifyCompanionProactive(profile CompanionProfile, preview string) {
	if s.hub.Count(CompanionSessionID) > 0 {
		return
	}
	s.notifyWG.Add(1)
	go func() {
		defer s.notifyWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_, _ = s.notifier.Send(ctx, permission.Notification{
			Event:     "companion_proactive",
			SessionID: CompanionSessionID,
			Title:     profile.Name,
			Body:      preview,
			Timestamp: time.Now().UTC(),
		})
	}()
}

// cancelCompanionPulse pre-empts an in-flight silent pulse so a real user
// message gets an instant, priority response.
func (s *Server) cancelCompanionPulse() {
	s.companionPulseMu.Lock()
	state := s.companionPulse
	s.companionPulseMu.Unlock()
	if state == nil {
		return
	}
	state.cancel()
	select {
	case <-state.done:
	case <-time.After(5 * time.Second):
	}
}

// companionUserPromptStarted is called when the user submits a real message to
// companion_main: cancel any silent pulse, then stamp activity/counters.
func (s *Server) companionUserPromptStarted() {
	s.cancelCompanionPulse()
	s.noteCompanionUserActivity()
}

// applyCompanionTurnResult parses the meta tag from a finished interactive
// turn, updates mood/wakeup and records the last assistant preview.
func (s *Server) applyCompanionTurnResult(raw string) CompanionProfile {
	clean, meta := extractCompanionMeta(raw)
	profile := s.applyCompanionMeta(meta)
	if strings.TrimSpace(clean) != "" {
		preview := companionFirstBubble(clean, 80)
		now := companionNow().Format(time.RFC3339)
		profile, _ = s.mutateCompanionProfile(func(p *CompanionProfile) error {
			p.LastMessagePreview = preview
			p.LastMessageAt = now
			return nil
		})
	}
	s.broadcastCompanionUpdate(profile)
	return profile
}
