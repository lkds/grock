package server

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (s *Server) studioWriteErr(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	var forbErr *studioForbiddenError
	if errors.As(err, &forbErr) {
		writeJSON(w, http.StatusForbidden, forbErr.Payload)
		return
	}
	var confErr *studioConflictError
	if errors.As(err, &confErr) {
		writeJSON(w, http.StatusConflict, confErr.Payload)
		return
	}
	var badErr *studioBadRequestError
	if errors.As(err, &badErr) {
		writeError(w, http.StatusBadRequest, badErr.Msg)
		return
	}
	var unavailErr *studioUnavailableError
	if errors.As(err, &unavailErr) {
		writeError(w, http.StatusServiceUnavailable, unavailErr.Msg)
		return
	}
	if errors.Is(err, errStudioNotFound) {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

func (s *Server) handleStudioBootstrap(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	m := s.studio
	settings, _ := m.store.LoadSettings(ctx)
	recipes, _ := loadStudioRecipes(m.dataDir)
	cat := m.catalog.Get(false)
	channels := m.bailian.Inspect(ctx, settings.DefaultBailianChannel)
	jobs, _ := m.store.ListJobs(ctx, 25)
	assetJobs, _ := m.store.ListAssetJobs(ctx, 40)
	outputs, _ := m.store.ListOutputs(ctx, 60, 0, "", "")
	outputsTotal, _ := m.store.CountOutputs(ctx, "", "")
	cacheStats := m.GetCacheStats(ctx)
	enhStyles, revStyles := splitCopilotStyles(loadStudioCopilotStyles(m.dataDir))
	rtConfig := loadStudioRuntimeConfig(m.dataDir)

	activeJobs := make([]StudioJob, 0)
	for _, j := range jobs {
		switch j.Status {
		case jobStatusQueued, jobStatusStartingGPU, jobStatusSyncingAssets, jobStatusStartingComfy, jobStatusRunning, jobStatusArchiving:
			activeJobs = append(activeJobs, j)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"recipes":            recipes,
		"copilotStyles":      map[string]any{"enhance": enhStyles, "reverse": revStyles},
		"runtimeConfig":      rtConfig,
		"catalogSummary":     cat.Summary,
		"families":           cat.Families,
		"assetsByFamily":     cat.AssetsByFamily,
		"colabVlmModels":     m.catalog.ListColabVLMModels(),
		"colabEnhanceModels": m.catalog.ListColabEnhanceModels(),
		"channels":           channels,
		"gpu":                m.buildGPUStatusSnapshot(ctx),
		"settings":           settings,
		"cacheStats":         cacheStats,
		"activeJobs":         activeJobs,
		"recentJobs":         jobs,
		"assetJobs":          assetJobs,
		"recentOutputs":      outputs,
		"outputsTotal":       outputsTotal,
		"activeReverseTask":  m.GetActiveReverseTask(),
		"activeEnhanceTask":  m.GetActiveEnhanceTask(),
		"deployments":        s.deploy.List(ctx),
	})
}

func (s *Server) handleStudioCatalog(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh") == "1"
	writeJSON(w, http.StatusOK, s.studio.catalog.Get(refresh))
}

func (s *Server) handleStudioListRecipes(w http.ResponseWriter, r *http.Request) {
	recipes, err := loadStudioRecipes(s.studio.dataDir)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recipes": recipes})
}

func isStudioAICaller(r *http.Request, bodyCaller string) bool {
	if r != nil && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Grock-Caller")), "ai") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(bodyCaller), "ai")
}

func (s *Server) checkStudioAIMutatingAllowed(w http.ResponseWriter, r *http.Request) bool {
	if !isStudioAICaller(r, "") {
		return true
	}
	st, err := s.studio.store.LoadSettings(r.Context())
	if err == nil && !st.IsAIAPIEnabled() {
		s.studioWriteErr(w, &studioForbiddenError{Payload: map[string]any{
			"error":     "AI 代理调用已在 Studio 设置中关闭",
			"aiBlocked": true,
			"rule":      "aiApiEnabled",
		}})
		return false
	}
	return true
}

func (s *Server) handleStudioSaveRecipe(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	var req StudioRecipe
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := saveCustomStudioRecipe(s.studio.dataDir, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"recipe": saved})
}

func (s *Server) handleStudioDeleteRecipe(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "recipe id required")
		return
	}
	if err := deleteCustomStudioRecipe(s.studio.dataDir, id); err != nil {
		if errors.Is(err, errStudioNotFound) {
			writeError(w, http.StatusNotFound, "recipe not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *Server) handleStudioUpdateRecipe(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	var req StudioRecipe
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := updateStudioRecipe(s.studio.dataDir, id, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recipe": saved})
}

func (s *Server) handleStudioResetRecipe(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	reset, err := resetBuiltinStudioRecipe(s.studio.dataDir, id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recipe": reset})
}

func (s *Server) handleStudioUpsertRecipePreset(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	var preset StudioRecipePreset
	if err := decodeJSON(r, &preset); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := upsertStudioRecipePreset(s.studio.dataDir, id, preset)
	if err != nil {
		if errors.Is(err, errStudioNotFound) {
			writeError(w, http.StatusNotFound, "recipe not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recipe": saved})
}

func (s *Server) handleStudioDeleteRecipePreset(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	presetID := strings.TrimSpace(r.PathValue("presetId"))
	saved, err := deleteStudioRecipePreset(s.studio.dataDir, id, presetID)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recipe": saved})
}

func (s *Server) handleStudioListCopilotStyles(w http.ResponseWriter, r *http.Request) {
	all := loadStudioCopilotStyles(s.studio.dataDir)
	enh, rev := splitCopilotStyles(all)
	kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	filtered := all
	if kind == copilotKindEnhance {
		filtered = enh
	} else if kind == copilotKindReverse {
		filtered = rev
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"styles":  filtered,
		"enhance": enh,
		"reverse": rev,
		"path":    studioCopilotStylesPath(s.studio.dataDir),
	})
}

func (s *Server) handleStudioSaveCopilotStyle(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	var req StudioCopilotStyle
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := saveStudioCopilotStyle(s.studio.dataDir, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	enh, rev := splitCopilotStyles(loadStudioCopilotStyles(s.studio.dataDir))
	writeJSON(w, http.StatusOK, map[string]any{
		"style":   saved,
		"enhance": enh,
		"reverse": rev,
	})
}

func (s *Server) handleStudioDeleteCopilotStyle(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	if err := deleteStudioCopilotStyle(s.studio.dataDir, kind, id); err != nil {
		if errors.Is(err, errStudioNotFound) {
			writeError(w, http.StatusNotFound, "style not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	enh, rev := splitCopilotStyles(loadStudioCopilotStyles(s.studio.dataDir))
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": id,
		"enhance": enh,
		"reverse": rev,
	})
}

func (s *Server) handleStudioResetCopilotStyle(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	kind := strings.TrimSpace(r.URL.Query().Get("kind"))
	reset, err := resetStudioCopilotStyle(s.studio.dataDir, kind, id)
	if err != nil {
		if errors.Is(err, errStudioNotFound) {
			writeError(w, http.StatusNotFound, "builtin style not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	enh, rev := splitCopilotStyles(loadStudioCopilotStyles(s.studio.dataDir))
	writeJSON(w, http.StatusOK, map[string]any{
		"style":   reset,
		"enhance": enh,
		"reverse": rev,
	})
}

func (s *Server) handleStudioGetRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"config": loadStudioRuntimeConfig(s.studio.dataDir),
		"path":   studioRuntimeConfigPath(s.studio.dataDir),
	})
}

func (s *Server) handleStudioPutRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	var req StudioRuntimeConfig
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := saveStudioRuntimeConfig(s.studio.dataDir, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	st, _ := s.studio.store.LoadSettings(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"config":   saved,
		"settings": st,
		"path":     studioRuntimeConfigPath(s.studio.dataDir),
	})
}

func (s *Server) handleStudioResetRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	reset, err := resetStudioRuntimeConfig(s.studio.dataDir)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	st, _ := s.studio.store.LoadSettings(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"config":   reset,
		"settings": st,
		"path":     studioRuntimeConfigPath(s.studio.dataDir),
	})
}

func (s *Server) handleStudioInspectWorkflow(w http.ResponseWriter, r *http.Request) {
	var req studioInspectWorkflowRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.studio.InspectComfyWorkflow(r.Context(), req)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleStudioChannels(w http.ResponseWriter, r *http.Request) {
	settings, _ := s.studio.store.LoadSettings(r.Context())
	st := s.studio.bailian.Inspect(r.Context(), settings.DefaultBailianChannel)
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleStudioGPUStatus(w http.ResponseWriter, r *http.Request) {
	refresh := r.URL.Query().Get("refresh") == "1"
	st := s.studio.GetGPUStatus(r.Context(), refresh)
	writeJSON(w, http.StatusOK, st)
}

func parseOptionalSessionName(r *http.Request) string {
	var body struct {
		SessionName string `json:"sessionName"`
	}
	if r.Body != nil {
		_ = decodeJSON(r, &body)
	}
	return strings.TrimSpace(body.SessionName)
}

func (s *Server) handleStudioGPUExtend(w http.ResponseWriter, r *http.Request) {
	st, err := s.studio.ExtendLease(r.Context(), parseOptionalSessionName(r))
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleStudioGPUFree(w http.ResponseWriter, r *http.Request) {
	if err := s.studio.FreeLeaseVRAM(r.Context(), parseOptionalSessionName(r)); err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleStudioGPUStop(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	if err := s.studio.StopActiveLease(r.Context(), parseOptionalSessionName(r)); err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopped": true})
}

func parseFFprobeFrameRate(raw string) float64 {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0/0" {
		return 0
	}
	if numStr, denStr, ok := strings.Cut(s, "/"); ok {
		num, err1 := strconv.ParseFloat(strings.TrimSpace(numStr), 64)
		den, err2 := strconv.ParseFloat(strings.TrimSpace(denStr), 64)
		if err1 == nil && err2 == nil && den > 0 {
			return mathRound2(num / den)
		}
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return mathRound2(v)
}

func mathRound2(v float64) float64 {
	return float64(int(v*100+0.5)) / 100
}

func probeLocalVideoInfo(ctx context.Context, path string) (width, height int, durationSec, fps float64) {
	pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pCtx, "ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_type,width,height,avg_frame_rate,r_frame_rate", "-of", "json", path)
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, 0, 0
	}
	var parsed struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecType    string `json:"codec_type"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			AvgFrameRate string `json:"avg_frame_rate"`
			RFrameRate   string `json:"r_frame_rate"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &parsed) != nil {
		return 0, 0, 0, 0
	}
	if d, err := strconv.ParseFloat(strings.TrimSpace(parsed.Format.Duration), 64); err == nil && d > 0 {
		durationSec = mathRound2(d)
	}
	for _, st := range parsed.Streams {
		if st.CodecType == "video" {
			width = st.Width
			height = st.Height
			fps = parseFFprobeFrameRate(st.AvgFrameRate)
			if fps <= 0 {
				fps = parseFFprobeFrameRate(st.RFrameRate)
			}
			break
		}
	}
	return width, height, durationSec, fps
}

func probeLocalAudioInfo(ctx context.Context, path string) (durationSec float64, sampleRate, channels int, codec string) {
	pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pCtx, "ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries", "stream=codec_name,sample_rate,channels:format=duration", "-of", "json", path)
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, 0, ""
	}
	var parsed struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			CodecName  string `json:"codec_name"`
			SampleRate string `json:"sample_rate"`
			Channels   int    `json:"channels"`
		} `json:"streams"`
	}
	if json.Unmarshal(out, &parsed) != nil {
		return 0, 0, 0, ""
	}
	if d, err := strconv.ParseFloat(strings.TrimSpace(parsed.Format.Duration), 64); err == nil && d > 0 {
		durationSec = mathRound2(d)
	}
	if len(parsed.Streams) > 0 {
		st := parsed.Streams[0]
		codec = strings.TrimSpace(st.CodecName)
		channels = st.Channels
		if sr, err := strconv.Atoi(strings.TrimSpace(st.SampleRate)); err == nil && sr > 0 {
			sampleRate = sr
		}
	}
	return durationSec, sampleRate, channels, codec
}

func (s *Server) handleStudioUpload(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	const maxImageUpload = 20 << 20
	const maxAudioUpload = 50 << 20
	const maxVideoUpload = 200 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxVideoUpload+256*1024)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "上传文件超过 200MB 限制或表单无效")
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "缺少 file 上传字段")
		return
	}
	defer file.Close()

	ext := strings.ToLower(filepath.Ext(hdr.Filename))
	mediaType := ""
	idPrefix := "ref"
	var maxBytes int64
	switch ext {
	case ".png", ".jpg", ".jpeg", ".webp":
		mediaType = "image"
		idPrefix = "ref"
		maxBytes = maxImageUpload
	case ".mp3", ".wav", ".flac", ".ogg", ".m4a", ".aac", ".opus":
		mediaType = "audio"
		idPrefix = "aud"
		maxBytes = maxAudioUpload
	case ".mp4", ".mov", ".webm", ".mkv", ".m4v":
		mediaType = "video"
		idPrefix = "vid"
		maxBytes = maxVideoUpload
	default:
		writeError(w, http.StatusBadRequest, "仅支持 PNG / JPG / WEBP 图片、MP4 / MOV / WEBM / MKV 视频或 MP3 / WAV / FLAC / OGG / M4A / AAC / OPUS 音频")
		return
	}

	uploadDir := s.studio.studioSubdir("uploads")
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	fname := newStudioID(idPrefix) + ext
	dstPath := filepath.Join(uploadDir, fname)
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	written, copyErr := io.Copy(dst, io.LimitReader(file, maxBytes+1))
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(dstPath)
		writeError(w, http.StatusInternalServerError, "写入上传文件失败")
		return
	}
	if written > maxBytes {
		_ = os.Remove(dstPath)
		switch mediaType {
		case "video":
			writeError(w, http.StatusBadRequest, "视频文件不能超过 200MB")
		case "audio":
			writeError(w, http.StatusBadRequest, "音频文件不能超过 50MB")
		default:
			writeError(w, http.StatusBadRequest, "图片不能超过 20MB")
		}
		return
	}

	resp := map[string]any{
		"path":      dstPath,
		"filename":  hdr.Filename,
		"size":      written,
		"mediaType": mediaType,
		"rawUrl":    "/api/files/raw?path=" + url.QueryEscape(dstPath),
	}
	if mediaType != "audio" {
		resp["thumbUrl"] = "/api/files/thumb?path=" + url.QueryEscape(dstPath) + "&w=360"
	}
	if mediaType == "video" {
		if vw, vh, vdur, vfps := probeLocalVideoInfo(r.Context(), dstPath); vw > 0 || vdur > 0 {
			resp["width"] = vw
			resp["height"] = vh
			resp["durationSec"] = vdur
			resp["fps"] = vfps
		}
	} else if mediaType == "audio" {
		if adur, asr, ach, acodec := probeLocalAudioInfo(r.Context(), dstPath); adur > 0 || asr > 0 || acodec != "" {
			resp["durationSec"] = adur
			resp["sampleRate"] = asr
			resp["channels"] = ach
			if acodec != "" {
				resp["codec"] = acodec
			}
		}
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleStudioListJobs(w http.ResponseWriter, r *http.Request) {
	limit := 30
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	jobs, err := s.studio.store.ListJobs(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

func (s *Server) handleStudioCreateJob(w http.ResponseWriter, r *http.Request) {
	var req studioSubmitJobRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if isStudioAICaller(r, req.Caller) {
		req.Caller = "ai"
	}
	job, err := s.studio.SubmitJob(r.Context(), req)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"job": job})
}

func (s *Server) handleStudioGetJob(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	job, err := s.studio.store.GetJob(r.Context(), id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	outs, _ := s.studio.store.ListOutputsByJob(r.Context(), id)
	if outs == nil {
		outs = []StudioOutput{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"job":     job,
		"outputs": outs,
	})
}

func (s *Server) handleStudioCancelJob(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	job, err := s.studio.CancelJob(r.Context(), id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

func (s *Server) handleStudioListOutputs(w http.ResponseWriter, r *http.Request) {
	limit, offset := 60, 0
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = v
	}
	if limit > 1000 {
		limit = 1000
	}
	if v, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && v >= 0 {
		offset = v
	}
	if jobID := strings.TrimSpace(r.URL.Query().Get("jobId")); jobID != "" {
		outs, err := s.studio.store.ListOutputsByJob(r.Context(), jobID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if outs == nil {
			outs = []StudioOutput{}
		}
		total := len(outs)
		if offset > len(outs) {
			offset = len(outs)
		}
		end := offset + limit
		if end > len(outs) {
			end = len(outs)
		}
		sliceOuts := outs[offset:end]
		writeJSON(w, http.StatusOK, map[string]any{
			"outputs": sliceOuts,
			"total":   total,
			"offset":  offset,
			"limit":   limit,
			"hasMore": end < total,
		})
		return
	}
	engine := strings.TrimSpace(r.URL.Query().Get("engine"))
	recipeID := strings.TrimSpace(r.URL.Query().Get("recipeId"))
	total, err := s.studio.store.CountOutputs(r.Context(), engine, recipeID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	outs, err := s.studio.store.ListOutputs(r.Context(), limit, offset, engine, recipeID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"outputs": outs,
		"total":   total,
		"offset":  offset,
		"limit":   limit,
		"hasMore": offset+len(outs) < total,
	})
}

func normalizeBatchOutputIDs(raw []string, max int) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	clean := make([]string, 0, len(raw))
	for _, item := range raw {
		for _, part := range strings.Split(item, ",") {
			id := strings.TrimSpace(part)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 || (max > 0 && len(clean) > max) {
		return nil, fmt.Errorf("请选择 1 到 %d 项作品（当前 %d 项）", max, len(clean))
	}
	return clean, nil
}

func parseBatchOutputIDs(r *http.Request) ([]string, error) {
	var raw []string
	if r.Method == http.MethodGet {
		raw = append(raw, r.URL.Query()["ids"]...)
		return normalizeBatchOutputIDs(raw, 500)
	}
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "application/json") {
		var req struct {
			IDs []string `json:"ids"`
		}
		if err := decodeJSON(r, &req); err != nil {
			return nil, err
		}
		raw = req.IDs
	} else {
		r.Body = http.MaxBytesReader(nil, r.Body, 1<<20)
		if strings.HasPrefix(ct, "multipart/form-data") {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				return nil, err
			}
		} else {
			if err := r.ParseForm(); err != nil {
				return nil, err
			}
		}
		raw = append(raw, r.Form["ids"]...)
		raw = append(raw, r.Form["ids[]"]...)
		if len(raw) == 0 {
			raw = append(raw, r.URL.Query()["ids"]...)
		}
	}
	return normalizeBatchOutputIDs(raw, 500)
}

func (s *Server) handleStudioDeleteOutput(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if err := s.studio.DeleteOutput(r.Context(), id); err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}

func (s *Server) handleStudioBatchDeleteOutputs(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ids, err := normalizeBatchOutputIDs(req.IDs, 500)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	deleted, freedBytes, err := s.studio.DeleteOutputsBatch(r.Context(), ids)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	total, _ := s.studio.store.CountOutputs(r.Context(), "", "")
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":      deleted,
		"deletedCount": len(deleted),
		"freedBytes":   freedBytes,
		"freedHuman":   formatBytesHuman(freedBytes),
		"total":        total,
		"cacheStats":   s.studio.GetCacheStats(r.Context()),
	})
}

func isWithinStudioOutputsRoot(rootDir, targetPath string) (string, bool) {
	if strings.TrimSpace(targetPath) == "" {
		return "", false
	}
	absRoot, err := filepath.Abs(filepath.Clean(rootDir))
	if err != nil {
		return "", false
	}
	absTarget, err := filepath.Abs(filepath.Clean(targetPath))
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	if realRoot, errR := filepath.EvalSymlinks(absRoot); errR == nil {
		if realTarget, errT := filepath.EvalSymlinks(absTarget); errT == nil {
			realRel, errRel := filepath.Rel(realRoot, realTarget)
			if errRel != nil || realRel == "." || realRel == ".." || strings.HasPrefix(realRel, ".."+string(filepath.Separator)) {
				return "", false
			}
			return realTarget, true
		}
	}
	return absTarget, true
}

func uniqueZipEntryName(used map[string]int, candidate string) string {
	base := filepath.Base(strings.TrimSpace(candidate))
	base = strings.ReplaceAll(base, "\x00", "")
	if base == "" || base == "." || base == "/" || base == `\` {
		base = "image.png"
	}
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		stem = "image"
	}
	name := base
	n := 1
	for {
		key := strings.ToLower(name)
		if _, exists := used[key]; !exists {
			used[key] = 1
			return name
		}
		n++
		name = fmt.Sprintf("%s_%d%s", stem, n, ext)
	}
}

func (s *Server) handleStudioBatchDownloadOutputs(w http.ResponseWriter, r *http.Request) {
	ids, err := parseBatchOutputIDs(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	type zipItem struct {
		path string
		name string
		info os.FileInfo
	}
	outputsRoot := s.studio.studioSubdir("outputs")
	usedNames := make(map[string]int, len(ids))
	items := make([]zipItem, 0, len(ids))
	for _, id := range ids {
		out, err := s.studio.store.GetOutput(r.Context(), id)
		if err != nil {
			continue
		}
		safePath, ok := isWithinStudioOutputsRoot(outputsRoot, out.LocalPath)
		if !ok {
			continue
		}
		info, err := os.Stat(safePath)
		if err != nil || info.IsDir() {
			continue
		}
		candName := strings.TrimSpace(out.Filename)
		if candName == "" {
			candName = filepath.Base(safePath)
		}
		items = append(items, zipItem{
			path: safePath,
			name: uniqueZipEntryName(usedNames, candName),
			info: info,
		})
	}
	if len(items) == 0 {
		writeError(w, http.StatusNotFound, "所选作品均无可用的本地文件（可能已清理）")
		return
	}

	zipName := fmt.Sprintf("grock-studio-%s.zip", time.Now().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", zipName))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	zw := zip.NewWriter(w)
	defer zw.Close()
	for _, it := range items {
		f, err := os.Open(it.path)
		if err != nil {
			continue
		}
		hdr, err := zip.FileInfoHeader(it.info)
		if err != nil {
			_ = f.Close()
			continue
		}
		hdr.Name = it.name
		hdr.Method = zip.Store
		ew, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = f.Close()
			continue
		}
		_, _ = io.Copy(ew, f)
		_ = f.Close()
	}
}

func (s *Server) handleStudioArchiveOutput(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	var body struct {
		ParentFID string `json:"parentFid"`
	}
	_ = decodeJSON(r, &body)
	if err := s.studio.ArchiveOutput(r.Context(), id, body.ParentFID); err != nil {
		s.studioWriteErr(w, err)
		return
	}
	out, _ := s.studio.store.GetOutput(r.Context(), id)
	writeJSON(w, http.StatusOK, map[string]any{"output": out})
}

func (s *Server) handleStudioGetSettings(w http.ResponseWriter, r *http.Request) {
	st, err := s.studio.store.LoadSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":   st,
		"cacheStats": s.studio.GetCacheStats(r.Context()),
	})
}

func (s *Server) handleStudioPutSettings(w http.ResponseWriter, r *http.Request) {
	var st StudioSettings
	if err := decodeJSON(r, &st); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := s.studio.store.SaveSettings(r.Context(), st)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":   saved,
		"cacheStats": s.studio.GetCacheStats(r.Context()),
	})
}

func (s *Server) handleStudioCachePrune(w http.ResponseWriter, r *http.Request) {
	count, reclaimed, err := s.studio.PruneArchivedOutputs(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"prunedCount":    count,
		"reclaimedBytes": reclaimed,
		"reclaimedHuman": formatBytesHuman(reclaimed),
		"cacheStats":     s.studio.GetCacheStats(r.Context()),
	})
}

func (s *Server) handleStudioEnhancePrompt(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	var req struct {
		Prompt     string `json:"prompt"`
		ChannelID  string `json:"channelId"`
		Model      string `json:"model"`
		Style      string `json:"style"`
		Extra      string `json:"extra"`
		RecipeHint string `json:"recipeHint"`
		GPUType    string `json:"gpuType"`
		RequestID  string `json:"requestId"`
		Async      bool   `json:"async"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Async && strings.EqualFold(strings.TrimSpace(req.ChannelID), "colab_gpu") {
		task, err := s.studio.StartColabEnhanceTask(r.Context(), req.Prompt, req.Model, req.Style, req.Extra, req.RecipeHint, req.GPUType, req.RequestID)
		if err != nil {
			s.studioWriteErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"task": task})
		return
	}
	res, err := s.studio.EnhancePrompt(r.Context(), req.Prompt, req.ChannelID, req.Model, req.Style, req.Extra, req.RecipeHint, req.GPUType, req.RequestID)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	resp := map[string]any{
		"prompt":       res.Prompt,
		"channelId":    res.ChannelID,
		"channelLabel": res.ChannelLabel,
		"model":        res.Model,
		"style":        res.Style,
	}
	if res.GPUType != "" {
		resp["gpuType"] = res.GPUType
	}
	if res.SessionName != "" {
		resp["sessionName"] = res.SessionName
	}
	if res.ChannelID == "colab_gpu" {
		resp["hotHit"] = res.HotHit
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStudioReversePrompt(w http.ResponseWriter, r *http.Request) {
	if !s.checkStudioAIMutatingAllowed(w, r) {
		return
	}
	var req struct {
		ImagePath  string `json:"imagePath"`
		ChannelID  string `json:"channelId"`
		Model      string `json:"model"`
		Style      string `json:"style"`
		Extra      string `json:"extra"`
		RecipeHint string `json:"recipeHint"`
		GPUType    string `json:"gpuType"`
		RequestID  string `json:"requestId"`
		Async      bool   `json:"async"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	settings, _ := s.studio.store.LoadSettings(r.Context())
	effChannel := strings.TrimSpace(req.ChannelID)
	if effChannel == "" && strings.EqualFold(strings.TrimSpace(settings.CopilotProvider), "colab_gpu") {
		effChannel = "colab_gpu"
	}
	if req.Async && strings.EqualFold(effChannel, "colab_gpu") {
		task, err := s.studio.StartColabReverseTask(r.Context(), req.ImagePath, req.Model, req.Style, req.Extra, req.RecipeHint, req.GPUType, req.RequestID)
		if err != nil {
			s.studioWriteErr(w, err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"task": task})
		return
	}
	res, err := s.studio.ReversePrompt(r.Context(), req.ImagePath, req.ChannelID, req.Model, req.Style, req.Extra, req.RecipeHint, req.GPUType, req.RequestID)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	resp := map[string]any{
		"prompt":       res.Prompt,
		"channelId":    res.ChannelID,
		"channelLabel": res.ChannelLabel,
		"model":        res.Model,
		"style":        res.Style,
	}
	if res.GPUType != "" {
		resp["gpuType"] = res.GPUType
	}
	if res.SessionName != "" {
		resp["sessionName"] = res.SessionName
	}
	if res.ChannelID == "colab_gpu" {
		resp["hotHit"] = res.HotHit
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleStudioGetReverseTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	task, err := s.studio.GetReverseTask(id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func (s *Server) handleStudioCancelReverseTask(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	task, err := s.studio.CancelReverseTask(id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"task": task})
}

func (s *Server) handleStudioListAssetJobs(w http.ResponseWriter, r *http.Request) {
	limit := 40
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	jobs, err := s.studio.store.ListAssetJobs(r.Context(), limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"assetJobs": jobs})
}

func (s *Server) handleStudioMigrateAssets(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AssetIDs  []string `json:"assetIds"`
		Filenames []string `json:"filenames"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, skipped, err := s.studio.SubmitAssetMigrations(r.Context(), req.AssetIDs, req.Filenames)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"created": created,
		"skipped": skipped,
	})
}

func (s *Server) handleStudioCancelAssetJob(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "asset job id required")
		return
	}
	job, err := s.studio.CancelAssetJob(r.Context(), id)
	if err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
}

func (s *Server) handleStudioWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.log.Printf("studio ws upgrade: %v", err)
		return
	}
	c := newStudioWSConn(conn)
	s.studio.addWS(c)
	defer s.studio.removeWS(c)
	go c.writePump()

	ctx := r.Context()
	settings, _ := s.studio.store.LoadSettings(ctx)
	jobs, _ := s.studio.store.ListJobs(ctx, 20)
	assetJobs, _ := s.studio.store.ListAssetJobs(ctx, 40)
	outputs, _ := s.studio.store.ListOutputs(ctx, 60, 0, "", "")
	outputsTotal, _ := s.studio.store.CountOutputs(ctx, "", "")
	channels := s.studio.bailian.Inspect(ctx, settings.DefaultBailianChannel)

	snapRaw, err := json.Marshal(studioWSFrame{
		Type: "studio_snapshot",
		Payload: map[string]any{
			"jobs":              jobs,
			"assetJobs":         assetJobs,
			"outputs":           outputs,
			"outputsTotal":      outputsTotal,
			"activeReverseTask": s.studio.GetActiveReverseTask(),
			"activeEnhanceTask": s.studio.GetActiveEnhanceTask(),
			"deployments":       s.deploy.List(ctx),
			"gpu":               s.studio.buildGPUStatusSnapshot(ctx),
			"channels":          channels,
			"settings":          settings,
			"cacheStats":        s.studio.GetCacheStats(ctx),
		},
		Time: time.Now().UnixMilli(),
	})
	if err == nil {
		c.enqueue(snapRaw)
	}

	conn.SetReadLimit(wsReadLimit)
	_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
	})

	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
		var ping struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(data, &ping) == nil && ping.Type == "ping" {
			if raw, merr := json.Marshal(studioWSFrame{Type: "pong", Time: time.Now().UnixMilli()}); merr == nil {
				c.enqueue(raw)
			}
		}
	}
}
