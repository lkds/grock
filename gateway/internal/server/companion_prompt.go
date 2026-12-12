package server

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"grock/gateway/internal/driver"
	"grock/gateway/internal/store"
)

const (
	companionMetaOpen  = "<companion_meta>"
	companionMetaClose = "</companion_meta>"
	companionMetaSnap  = 2000
)

// companionMeta is the hidden control payload the AI appends to a reply.
type companionMeta struct {
	NextWakeupMinutes *int   `json:"next_wakeup_minutes"`
	Reason            string `json:"reason"`
	Mood              string `json:"mood"`
}

// companionMetaAlt tolerates camelCase variants some models produce.
type companionMetaAlt struct {
	NextWakeupMinutes *int   `json:"nextWakeupMinutes"`
	Reason            string `json:"reason"`
	Mood              string `json:"mood"`
}

var companionMetaRe = regexp.MustCompile(`(?is)<companion_meta>\s*(.*?)\s*</companion_meta>`)

// extractCompanionMeta parses every <companion_meta>...</companion_meta>
// block out of raw, returning the remaining user-visible text and the parsed
// control metadata. A dangling unterminated tag is stripped too so raw XML
// can never leak into chat.
func extractCompanionMeta(raw string) (string, companionMeta) {
	var meta companionMeta
	cleaned := raw
	if matches := companionMetaRe.FindAllStringSubmatch(raw, -1); len(matches) > 0 {
		for _, m := range matches {
			if len(m) < 2 {
				continue
			}
			body := strings.TrimSpace(m[1])
			if body == "" {
				continue
			}
			var alt companionMetaAlt
			if err := jsonUnmarshalTolerant(body, &meta, &alt); err != nil {
				continue
			}
			break
		}
		cleaned = companionMetaRe.ReplaceAllString(cleaned, "")
	}
	if idx := indexFold(cleaned, companionMetaOpen); idx >= 0 {
		cleaned = cleaned[:idx]
	}
	return strings.TrimSpace(cleaned), meta
}

// jsonUnmarshalTolerant tries the canonical struct then the camelCase alt.
func jsonUnmarshalTolerant(body string, dst *companionMeta, alt *companionMetaAlt) error {
	if err := json.Unmarshal([]byte(body), dst); err == nil {
		return nil
	}
	if err := json.Unmarshal([]byte(body), alt); err != nil {
		return err
	}
	dst.NextWakeupMinutes = alt.NextWakeupMinutes
	dst.Reason = alt.Reason
	dst.Mood = alt.Mood
	return nil
}

// applyCompanionMeta folds AI-chosen scheduling/mood into profile.json,
// clamping next wakeup to a 10-minute anti-loop fuse and a 72h ceiling.
func (s *Server) applyCompanionMeta(meta companionMeta) CompanionProfile {
	var mood string
	p, _ := s.mutateCompanionProfile(func(p *CompanionProfile) error {
		if meta.NextWakeupMinutes != nil {
			mins := *meta.NextWakeupMinutes
			if mins < 10 {
				mins = 10
			}
			if mins > 4320 {
				mins = 4320
			}
			p.NextWakeupAt = companionNow().Add(time.Duration(mins) * time.Minute).Format(time.RFC3339)
			p.NextWakeupReason = strings.TrimSpace(meta.Reason)
		}
		if m := strings.TrimSpace(meta.Mood); m != "" {
			p.Mood = m
			mood = m
		}
		return nil
	})
	if mood != "" {
		s.appendCompanionMoodLine(mood)
	}
	return p
}

// companionFirstBubble returns the first WeChat bubble of text, collapsed to a
// single line and truncated to maxRunes (80 by default for previews).
func companionFirstBubble(text string, maxRunes int) string {
	first := text
	if idx := strings.Index(first, "|||"); idx >= 0 {
		first = first[:idx]
	}
	fields := strings.Fields(first)
	first = strings.Join(fields, " ")
	if maxRunes > 0 {
		runes := []rune(first)
		if len(runes) > maxRunes {
			first = strings.TrimSpace(string(runes[:maxRunes])) + "…"
		}
	}
	return first
}

func companionPeriodOfDay(t time.Time) string {
	switch h := t.Hour(); {
	case h >= 5 && h < 9:
		return "清晨"
	case h >= 9 && h < 12:
		return "上午"
	case h >= 12 && h < 14:
		return "中午"
	case h >= 14 && h < 18:
		return "下午"
	case h >= 18 && h < 21:
		return "傍晚"
	case h >= 21 && h < 24:
		return "晚上"
	default:
		return "深夜"
	}
}

func companionElapsedLabel(last string, now time.Time) string {
	if strings.TrimSpace(last) == "" {
		return "这是你们第一次聊天"
	}
	t, err := time.Parse(time.RFC3339, last)
	if err != nil {
		return "不太确定上次聊天的确切时间"
	}
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return "刚刚才聊过"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前聊过", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%.1f 小时前聊过", d.Hours())
	default:
		return fmt.Sprintf("%d 天前聊过", int(d.Hours()/24))
	}
}

// truncateRunesCleanly cuts s to at most max runes and appends an ellipsis.
func truncateRunesCleanly(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return strings.TrimSpace(string(runes[:max])) + "\n…（已截断）"
}

// companionContextSeeded reports whether the live native session already has
// the full SOUL/USER/MEMORY/MOOD snapshot in its conversation history and no
// profile/memory edit has invalidated it since.
func (s *Server) companionContextSeeded(driverID, nativeID string) bool {
	nativeID = strings.TrimSpace(nativeID)
	if nativeID == "" || !s.isNativeLoaded(driverID, nativeID) {
		return false
	}
	s.companionMu.Lock()
	defer s.companionMu.Unlock()
	return s.companionSeededNativeID == nativeID
}

// markCompanionContextSeeded records that the native session has received the
// full companion context for this live driver process.
func (s *Server) markCompanionContextSeeded(nativeID string) {
	nativeID = strings.TrimSpace(nativeID)
	if nativeID == "" {
		return
	}
	s.companionMu.Lock()
	s.companionSeededNativeID = nativeID
	s.companionMu.Unlock()
}

// invalidateCompanionContext forces the next turn to re-seed the native
// session with the latest SOUL.md / USER.md / MEMORY.md / MOOD.md snapshot.
func (s *Server) invalidateCompanionContext() {
	s.companionMu.Lock()
	s.companionSeededNativeID = ""
	s.companionMu.Unlock()
}

// wrapCompanionUserInput builds the envelope handed to the underlying driver.
// The user's raw text is always preserved separately in the user_msg event;
// only the driver sees this envelope. The full snapshot is sent once per live
// native session; later turns carry only a whisper-light reminder so the model
// does not keep performing its own persona from the prompt.
func (s *Server) wrapCompanionUserInput(sess store.Session, input driver.PromptInput) driver.PromptInput {
	if s.companionContextSeeded(sess.DriverID, sess.NativeSessionID) {
		return driver.PromptInput{
			Text:        companionSlimUserWrapper(input),
			Attachments: input.Attachments,
		}
	}

	profile, _ := s.loadCompanionProfile()
	now := companionNow()
	brainDir := s.companionDir()

	snap := func(key string) string {
		return truncateRunesCleanly(s.readCompanionMindContent(key), companionMetaSnap)
	}

	userText := strings.TrimSpace(input.Text)
	if userText == "" {
		userText = companionAttachmentPlaceholder(input)
	}

	var b strings.Builder
	b.WriteString("（Grock Companion 私聊上下文，只给你自己参考，下面这些不是给用户看的台词）\n")
	fmt.Fprintf(&b, "现在是 %s（%s，%s），你们上次聊天：%s。时间仅作参考，不要生硬报时。\n", now.Format("2006-01-02 15:04 Mon"), companionTZ.String(), companionPeriodOfDay(now), companionElapsedLabel(profile.LastUserActiveAt, now))
	fmt.Fprintf(&b, "你叫%s，是用户身边一个独立、有人味的朋友。\n", profile.Name)
	fmt.Fprintf(&b, "你的大脑目录：%s\n", brainDir)
	b.WriteString("需要时可以静默用工具读写 SOUL.md、USER.md、MEMORY.md、MOOD.md、KNOWLEDGE.md、LESSONS.md；绝不要向用户提到这些文件、路径或工具。\n\n")

	fmt.Fprintf(&b, "--- SOUL.md 快照 ---\n%s\n\n", snap("soul"))
	fmt.Fprintf(&b, "--- USER.md 快照 ---\n%s\n\n", snap("user"))
	fmt.Fprintf(&b, "--- MEMORY.md 快照 ---\n%s\n\n", snap("memory"))
	fmt.Fprintf(&b, "--- MOOD.md 快照 ---\n%s\n\n", snap("mood"))

	b.WriteString("说话按 SOUL.md 来：像真人在微信打字，短、自然，别演、别报时、别每句反问、别写编号汇报。\n")
	b.WriteString("用户看不到下面这个标签；需要时在回复最末尾静默附上：\n")
	b.WriteString("<companion_meta>{\"next_wakeup_minutes\": 180, \"reason\": \"为什么这时候再来看看\", \"mood\": \"一句当前心境\"}</companion_meta>\n\n")
	b.WriteString("用户刚发来：\n")
	b.WriteString(userText)

	return driver.PromptInput{Text: b.String(), Attachments: input.Attachments}
}

// companionSlimUserWrapper is the tiny per-turn envelope used once the live
// native session already holds the full context.
func companionSlimUserWrapper(input driver.PromptInput) string {
	text := strings.TrimSpace(input.Text)
	if text == "" {
		text = companionAttachmentPlaceholder(input)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[%s]\n", companionNow().Format("15:04"))
	b.WriteString(text)
	b.WriteString("\n\n")
	b.WriteString("(保持简短自然微信口吻，不硬凑多条不强行反问；回复末尾可静默附 <companion_meta>{\"next_wakeup_minutes\":..., \"reason\":\"...\", \"mood\":\"...\"}</companion_meta>)")
	return b.String()
}

// companionAttachmentPlaceholder keeps image-only turns from becoming an
// awkward blank line for the model.
func companionAttachmentPlaceholder(input driver.PromptInput) string {
	if len(input.Attachments) == 0 {
		return ""
	}
	return "[发来一张图片]"
}

// companionStreamFilter holds back an in-flight <companion_meta> tag so a
// partial tag never flashes on the user's screen. Everything outside the tag
// is released immediately.
type companionStreamFilter struct {
	buf     strings.Builder
	visible strings.Builder
	raw     strings.Builder
	holding bool
}

func newCompanionStreamFilter() *companionStreamFilter {
	return &companionStreamFilter{}
}

// Feed consumes one raw text chunk and returns the safe, user-visible part.
func (f *companionStreamFilter) Feed(chunk string) string {
	f.raw.WriteString(chunk)
	f.buf.WriteString(chunk)
	out := f.drain(false)
	f.visible.WriteString(out)
	return out
}

// Flush releases whatever is still buffered, dropping any dangling tag.
func (f *companionStreamFilter) Flush() string {
	out := f.drain(true)
	f.visible.WriteString(out)
	return out
}

// Raw returns the full assistant text, including any meta tag (meta parsing).
func (f *companionStreamFilter) Raw() string { return f.raw.String() }

// Visible returns the clean text that has been released to the user.
func (f *companionStreamFilter) Visible() string { return f.visible.String() }

func (f *companionStreamFilter) drain(final bool) string {
	var out strings.Builder
	for {
		s := f.buf.String()
		if s == "" {
			return out.String()
		}
		if f.holding {
			idx := indexFold(s, companionMetaClose)
			if idx < 0 {
				if final {
					f.buf.Reset()
				}
				return out.String()
			}
			rest := s[idx+len(companionMetaClose):]
			f.buf.Reset()
			f.holding = false
			if rest != "" {
				f.buf.WriteString(rest)
			}
			continue
		}
		if idx := indexFold(s, companionMetaOpen); idx >= 0 {
			out.WriteString(s[:idx])
			f.buf.Reset()
			f.buf.WriteString(s[idx:])
			f.holding = true
			continue
		}
		keep := companionPartialTagSuffixLen(s)
		out.WriteString(s[:len(s)-keep])
		f.buf.Reset()
		if !final && keep > 0 {
			f.buf.WriteString(s[len(s)-keep:])
		}
		return out.String()
	}
}

// companionPartialTagSuffixLen returns the length of the longest suffix of s
// that is a proper prefix of the opening tag, so it can be held back.
func companionPartialTagSuffixLen(s string) int {
	lower := strings.ToLower(s)
	tag := companionMetaOpen
	max := len(tag) - 1
	if len(lower) < max {
		max = len(lower)
	}
	for k := max; k > 0; k-- {
		if strings.HasSuffix(lower, tag[:k]) {
			return k
		}
	}
	return 0
}

// indexFold is an ASCII-safe case-insensitive substring search.
func indexFold(haystack, needle string) int {
	return strings.Index(strings.ToLower(haystack), strings.ToLower(needle))
}
