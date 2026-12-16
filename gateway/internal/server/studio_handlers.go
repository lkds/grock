package server

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func (s *Server) studioWriteErr(w http.ResponseWriter, err error) {
	if err == nil {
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

	activeJobs := make([]StudioJob, 0)
	for _, j := range jobs {
		switch j.Status {
		case jobStatusQueued, jobStatusStartingGPU, jobStatusSyncingAssets, jobStatusStartingComfy, jobStatusRunning, jobStatusArchiving:
			activeJobs = append(activeJobs, j)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"recipes":        recipes,
		"catalogSummary": cat.Summary,
		"families":           cat.Families,
		"assetsByFamily":     cat.AssetsByFamily,
		"colabVlmModels":     m.catalog.ListColabVLMModels(),
		"colabEnhanceModels": m.catalog.ListColabEnhanceModels(),
		"channels":           channels,
		"gpu":                m.buildGPUStatusSnapshot(ctx),
		"settings":           settings,
		"cacheStats":    cacheStats,
		"activeJobs":    activeJobs,
		"recentJobs":    jobs,
		"assetJobs":     assetJobs,
		"recentOutputs":     outputs,
		"outputsTotal":      outputsTotal,
		"activeReverseTask": m.GetActiveReverseTask(),
		"activeEnhanceTask": m.GetActiveEnhanceTask(),
		"deployments":       s.deploy.List(ctx),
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

func (s *Server) handleStudioSaveRecipe(w http.ResponseWriter, r *http.Request) {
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
	if err := s.studio.StopActiveLease(r.Context(), parseOptionalSessionName(r)); err != nil {
		s.studioWriteErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopped": true})
}

func (s *Server) handleStudioUpload(w http.ResponseWriter, r *http.Request) {
	const maxUpload = 20 << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload+64*1024)
	if err := r.ParseMultipartForm(maxUpload); err != nil {
		writeError(w, http.StatusBadRequest, "上传图片超过 20MB 限制或表单无效")
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "缺少 file 上传字段")
		return
	}
	defer file.Close()

	ext := strings.ToLower(filepath.Ext(hdr.Filename))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".webp":
	default:
		writeError(w, http.StatusBadRequest, "仅支持 PNG / JPG / WEBP 图片")
		return
	}

	uploadDir := s.studio.studioSubdir("uploads")
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	fname := newStudioID("ref") + ext
	dstPath := filepath.Join(uploadDir, fname)
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	written, copyErr := io.Copy(dst, io.LimitReader(file, maxUpload+1))
	closeErr := dst.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(dstPath)
		writeError(w, http.StatusInternalServerError, "写入参考图失败")
		return
	}
	if written > maxUpload {
		_ = os.Remove(dstPath)
		writeError(w, http.StatusBadRequest, "图片不能超过 20MB")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"path":     dstPath,
		"filename": hdr.Filename,
		"size":     written,
		"thumbUrl": "/api/files/thumb?path=" + url.QueryEscape(dstPath) + "&w=360",
	})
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
	writeJSON(w, http.StatusOK, map[string]any{"job": job})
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
