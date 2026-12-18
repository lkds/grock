#!/usr/bin/env python3
"""Python client & CLI controller for Grock AI Studio (/api/studio/*).

Allows AI agents (Skill CLI and MCP Server) to inspect Studio status/guardrails,
list recipes & compatible same-family assets, upload reference/source images,
submit generation/edit/upscale/inpaint/cutout jobs that appear live in the Web/Android
gallery, inspect outputs, reverse/enhance prompts, and import ComfyUI workflows.
"""

from __future__ import annotations

import argparse
import base64
import io
import json
import mimetypes
import os
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

DEFAULT_URL = "http://127.0.0.1:8787"
DEFAULT_ENV_FILE = "/root/grock/data/gateway.env"
DEFAULT_STUDIO_DATA_DIR = "/root/grock/data"

IMAGE_EXTS = {".png", ".jpg", ".jpeg", ".webp"}
VIDEO_EXTS = {".mp4", ".mov", ".webm", ".mkv", ".m4v"}
AUDIO_EXTS = {".mp3", ".wav", ".flac", ".ogg", ".m4a", ".aac", ".opus"}
MEDIA_EXTS = IMAGE_EXTS | VIDEO_EXTS | AUDIO_EXTS
MAX_IMAGE_UPLOAD_BYTES = 20 << 20
MAX_AUDIO_UPLOAD_BYTES = 50 << 20
MAX_VIDEO_UPLOAD_BYTES = 200 << 20


class StudioAPIError(RuntimeError):
    """Structured HTTP error returned by Grock Studio API (including 403/409 guardrails)."""

    def __init__(self, status: int, payload: Optional[Dict[str, Any]], message: str) -> None:
        super().__init__(message)
        self.status = status
        self.payload = payload or {}
        self.message = message

    def to_dict(self) -> Dict[str, Any]:
        out: Dict[str, Any] = {
            "status": self.status,
            "error": self.message,
        }
        for key in (
            "aiBlocked",
            "requiresConfirm",
            "confirmFlag",
            "rule",
            "gpuType",
            "allowedGpus",
            "channelId",
            "maxBatch",
            "requested",
            "requiresChannelSwitch",
            "suggestedChannel",
            "capability",
            "gpuBusy",
        ):
            if key in self.payload:
                out[key] = self.payload[key]
        if self.payload.get("requiresConfirm") and self.payload.get("confirmFlag"):
            out["hint"] = (
                f"需要用户明确确认后再重试（传入 {self.payload['confirmFlag']}=true），"
                "或让用户在 Studio 设置中调整拦截规则。"
            )
        elif self.payload.get("aiBlocked"):
            out["hint"] = "被 Studio AI 拦截规则拒绝；如需放开，请在 Studio 设置面板修改对应规则。"
        return out


def load_env_file(path: str) -> Dict[str, str]:
    vals: Dict[str, str] = {}
    p = Path(path)
    if not p.is_file():
        return vals
    try:
        for raw in p.read_text(encoding="utf-8").splitlines():
            line = raw.strip()
            if not line or line.startswith("#"):
                continue
            if line.startswith("export "):
                line = line[len("export "):].strip()
            if "=" not in line:
                continue
            k, v = line.split("=", 1)
            k = k.strip()
            v = v.strip()
            if len(v) >= 2 and v[0] == v[-1] and v[0] in ("'", '"'):
                v = v[1:-1]
            vals[k] = v
    except OSError:
        pass
    return vals


def get_config() -> Tuple[str, str]:
    env_vals = load_env_file(os.environ.get("GROCK_ENV_FILE", DEFAULT_ENV_FILE))
    base_url = (
        os.environ.get("GROCK_URL")
        or env_vals.get("GROCK_URL")
        or DEFAULT_URL
    ).rstrip("/")
    token = os.environ.get("GROCK_TOKEN") or env_vals.get("GROCK_TOKEN") or ""
    return base_url, token


def _opener() -> urllib.request.OpenerDirector:
    return urllib.request.build_opener(urllib.request.ProxyHandler({}))


def api_request(
    method: str,
    path: str,
    body: Optional[Dict[str, Any]] = None,
    timeout: int = 45,
    caller: str = "ai",
) -> Any:
    base_url, token = get_config()
    url = base_url + path
    headers: Dict[str, str] = {"Accept": "application/json"}
    if token:
        headers["Authorization"] = f"Bearer {token}"
    if caller:
        headers["X-Grock-Caller"] = caller
    data = None
    if body is not None:
        data = json.dumps(body, ensure_ascii=False).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with _opener().open(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            return json.loads(raw) if raw.strip() else {}
    except urllib.error.HTTPError as e:
        raw_err = e.read().decode("utf-8", errors="replace")
        payload: Dict[str, Any] = {}
        msg = raw_err
        try:
            parsed = json.loads(raw_err)
            if isinstance(parsed, dict):
                payload = parsed
                msg = str(parsed.get("error") or raw_err)
        except Exception:
            pass
        raise StudioAPIError(e.code, payload, msg) from e
    except urllib.error.URLError as e:
        raise StudioAPIError(503, {}, f"无法连接 Grock Gateway ({base_url}): {e.reason}") from e


def upload_image(file_path: str, timeout: int = 180, caller: str = "ai") -> Dict[str, Any]:
    """Upload a local image (PNG/JPG/WEBP) or video (MP4/MOV/WEBM/MKV/M4V) to /api/studio/uploads."""
    p = Path(file_path).expanduser().resolve()
    if not p.is_file():
        raise StudioAPIError(400, {}, f"本地文件不存在: {file_path}")
    ext = p.suffix.lower()
    if ext not in MEDIA_EXTS:
        raise StudioAPIError(400, {}, f"仅支持 PNG/JPG/WEBP 图片、MP4/MOV/WEBM/MKV 视频或 MP3/WAV/FLAC/OGG/M4A/AAC/OPUS 音频，当前为: {ext or '未知'}")
    is_vid = ext in VIDEO_EXTS
    is_aud = ext in AUDIO_EXTS
    limit_bytes = MAX_VIDEO_UPLOAD_BYTES if is_vid else (MAX_AUDIO_UPLOAD_BYTES if is_aud else MAX_IMAGE_UPLOAD_BYTES)
    file_size = p.stat().st_size
    if file_size > limit_bytes:
        limit_mb = limit_bytes // (1 << 20)
        raise StudioAPIError(400, {}, f"文件过大 ({file_size // (1 << 20)}MB > {limit_mb}MB 上限): {p.name}")
    raw_bytes = p.read_bytes()
    ctype = mimetypes.guess_type(p.name)[0] or ("video/mp4" if ext == ".mp4" else ("audio/mpeg" if ext == ".mp3" else "application/octet-stream"))

    boundary = f"grockStudioBoundary{uuid.uuid4().hex}"
    body = b"".join([
        f"--{boundary}\r\n".encode("ascii"),
        (
            f'Content-Disposition: form-data; name="file"; filename="{p.name}"\r\n'
            f"Content-Type: {ctype}\r\n\r\n"
        ).encode("utf-8"),
        raw_bytes,
        f"\r\n--{boundary}--\r\n".encode("ascii"),
    ])

    base_url, token = get_config()
    url = base_url + "/api/studio/uploads"
    headers = {
        "Accept": "application/json",
        "Content-Type": f"multipart/form-data; boundary={boundary}",
        "Content-Length": str(len(body)),
    }
    if token:
        headers["Authorization"] = f"Bearer {token}"
    if caller:
        headers["X-Grock-Caller"] = caller

    req = urllib.request.Request(url, data=body, headers=headers, method="POST")
    try:
        with _opener().open(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            return json.loads(raw) if raw.strip() else {}
    except urllib.error.HTTPError as e:
        raw_err = e.read().decode("utf-8", errors="replace")
        payload: Dict[str, Any] = {}
        msg = raw_err
        try:
            parsed = json.loads(raw_err)
            if isinstance(parsed, dict):
                payload = parsed
                msg = str(parsed.get("error") or raw_err)
        except Exception:
            pass
        raise StudioAPIError(e.code, payload, msg) from e
    except urllib.error.URLError as e:
        raise StudioAPIError(503, {}, f"无法连接 Grock Gateway ({base_url}): {e.reason}") from e


def _is_existing_studio_image(path: str) -> bool:
    s = (path or "").strip()
    if not s or not os.path.isfile(s):
        return False
    norm = os.path.abspath(s).replace("\\", "/")
    roots = [
        os.path.join(os.environ.get("GROCK_STUDIO_DATA_DIR", DEFAULT_STUDIO_DATA_DIR), "studio", "uploads"),
        os.path.join(os.environ.get("GROCK_STUDIO_DATA_DIR", DEFAULT_STUDIO_DATA_DIR), "studio", "outputs"),
    ]
    for root in roots:
        r_norm = os.path.abspath(root).replace("\\", "/").rstrip("/") + "/"
        if norm.startswith(r_norm):
            return True
    # Also handle isolated test temp dirs using standard /studio/uploads/ or /studio/outputs/ layout
    return "/studio/uploads/" in norm or "/studio/outputs/" in norm


def ensure_studio_image(path: str) -> str:
    """Return an already-managed Studio uploads/outputs path, or upload a local file first."""
    s = (path or "").strip()
    if not s:
        raise StudioAPIError(400, {}, "图片路径不能为空")
    if _is_existing_studio_image(s):
        return os.path.abspath(s)
    res = upload_image(s)
    uploaded = str(res.get("path") or "").strip()
    if not uploaded:
        raise StudioAPIError(500, {}, "上传图片未返回有效服务器路径")
    return uploaded


def get_status(refresh: bool = False) -> Dict[str, Any]:
    """Fetch current Studio AI guardrail settings, GPU hot leases/quota, and Bailian channels."""
    set_res = api_request("GET", "/api/studio/settings")
    gpu_path = "/api/studio/gpu?refresh=1" if refresh else "/api/studio/gpu"
    gpu_res = api_request("GET", gpu_path)
    ch_res = api_request("GET", "/api/studio/channels")
    return {
        "settings": set_res.get("settings") or {},
        "cacheStats": set_res.get("cacheStats") or {},
        "gpu": gpu_res or {},
        "channels": ch_res or {},
    }


def list_recipes(category: str = "", engine: str = "", full: bool = False) -> List[Dict[str, Any]]:
    res = api_request("GET", "/api/studio/recipes")
    recipes = res.get("recipes") or []
    cat_q = (category or "").strip().lower()
    eng_q = (engine or "").strip().lower()
    out: List[Dict[str, Any]] = []
    for r in recipes:
        r_eng = str(r.get("engine") or "").lower()
        r_cat = str(r.get("category") or "").lower()
        if eng_q and r_eng != eng_q:
            continue
        if cat_q:
            r_mt = str(r.get("mediaType") or "").lower()
            if cat_q == "generate":
                if not (r_cat == "generate" or (r_cat == "" and r_eng == "colab_comfy")):
                    continue
            elif cat_q == "video":
                if r_cat != "video" and r_mt != "video":
                    continue
            elif cat_q == "audio":
                if r_cat != "audio" and r_mt != "audio":
                    continue
            elif r_cat != cat_q:
                continue
        if full:
            out.append(r)
        else:
            out.append({
                "id": r.get("id"),
                "name": r.get("name"),
                "subtitle": r.get("subtitle"),
                "engine": r.get("engine"),
                "mediaType": r.get("mediaType") or "image",
                "category": r.get("category"),
                "family": r.get("family"),
                "minVramGb": r.get("minVramGb"),
                "presets": [
                    {"id": p.get("id"), "label": p.get("label")}
                    for p in (r.get("presets") or [])
                ],
                "inputs": [
                    {
                        "key": i.get("key"),
                        "type": i.get("type"),
                        "label": i.get("label"),
                        "required": bool(i.get("required")),
                        "advanced": bool(i.get("advanced")),
                        "default": i.get("default"),
                    }
                    for i in (r.get("inputs") or [])
                ],
            })
    return out


def get_recipe(recipe_id: str) -> Dict[str, Any]:
    rid = (recipe_id or "").strip()
    if not rid:
        raise StudioAPIError(400, {}, "recipe_id 不能为空")
    res = api_request("GET", "/api/studio/recipes")
    for r in res.get("recipes") or []:
        if r.get("id") == rid:
            return r
    raise StudioAPIError(404, {}, f"未找到配方: {rid}")


def list_assets(
    family: str = "",
    role: str = "",
    search: str = "",
    limit: int = 50,
    refresh: bool = False,
) -> Dict[str, Any]:
    path = "/api/studio/catalog?refresh=1" if refresh else "/api/studio/catalog"
    cat = api_request("GET", path)
    by_fam = cat.get("assetsByFamily") or {}
    role_map = {
        "diffusion_model": "diffusion_models",
        "lora": "loras",
        "text_encoder": "text_encoders",
        "vae": "vaes",
        "upscaler": "upscalers",
        "controlnet": "controlnets",
        "aux": "aux_models",
    }
    fam_filter = (family or "").strip()
    role_filter = (role or "").strip().lower()
    search_q = (search or "").strip().lower()

    results: List[Dict[str, Any]] = []
    for fam_key, grp in by_fam.items():
        if fam_filter and fam_key != fam_filter:
            continue
        fields = [role_map[role_filter]] if role_filter in role_map else list(role_map.values())
        for fld in fields:
            for item in grp.get(fld) or []:
                fn = str(item.get("canonical_filename") or "")
                notes = str(item.get("notes") or "")
                twords = item.get("trigger_words") or []
                hay = f"{fn} {notes} {' '.join(twords)}".lower()
                if search_q and search_q not in hay:
                    continue
                results.append({
                    "family": fam_key,
                    "role": item.get("role"),
                    "filename": fn,
                    "sizeHuman": item.get("size_human"),
                    "preferredSource": item.get("preferred_source"),
                    "triggerWords": twords,
                    "notes": notes,
                })
                if len(results) >= max(1, limit):
                    return {"assets": results, "summary": cat.get("summary") or {}}
    return {"assets": results, "summary": cat.get("summary") or {}}


def parse_lora_spec(raw: Any) -> Dict[str, Any]:
    if isinstance(raw, dict):
        return dict(raw)
    s = str(raw or "").strip()
    if not s:
        raise StudioAPIError(400, {}, "空 LoRA 参数")
    parts = s.split(":")
    name = parts[0].strip()
    strength = 0.7
    obj: Dict[str, Any] = {"name": name, "strength": strength}
    if len(parts) >= 2 and parts[1].strip():
        try:
            strength = float(parts[1].strip())
            obj["strength"] = strength
        except ValueError as e:
            raise StudioAPIError(400, {}, f"无效的 LoRA 权重 '{s}': {e}") from e
    if len(parts) >= 3 and parts[2].strip():
        try:
            obj["strength_clip"] = float(parts[2].strip())
        except ValueError as e:
            raise StudioAPIError(400, {}, f"无效的 LoRA CLIP 权重 '{s}': {e}") from e
    return obj


def _snap_32(val: int) -> int:
    return max(512, min(2048, ((int(val) + 16) // 32) * 32))


def get_job(job_id: str) -> Dict[str, Any]:
    jid = (job_id or "").strip()
    if not jid:
        raise StudioAPIError(400, {}, "job_id 不能为空")
    return api_request("GET", f"/api/studio/jobs/{urllib.parse.quote(jid)}")


def list_jobs(limit: int = 15) -> List[Dict[str, Any]]:
    res = api_request("GET", f"/api/studio/jobs?limit={max(1, int(limit))}")
    return res.get("jobs") or []


def cancel_job(job_id: str) -> Dict[str, Any]:
    jid = (job_id or "").strip()
    if not jid:
        raise StudioAPIError(400, {}, "job_id 不能为空")
    return api_request("POST", f"/api/studio/jobs/{urllib.parse.quote(jid)}/cancel", body={})


def wait_job(job_id: str, timeout: float = 600.0, poll_sec: float = 3.0) -> Dict[str, Any]:
    deadline = time.monotonic() + max(5.0, float(timeout))
    last: Dict[str, Any] = {}
    while True:
        res = get_job(job_id)
        last = res
        job = res.get("job") or {}
        st = str(job.get("status") or "").lower()
        if st in ("done", "failed", "cancelled"):
            return res
        if time.monotonic() >= deadline:
            return {
                "job": job,
                "outputs": res.get("outputs") or [],
                "timedOut": True,
                "message": f"等待任务超时 ({int(timeout)}s)，任务仍在后台运行，请稍后查询 {job_id} 或在画廊查看。",
            }
        time.sleep(max(0.2, float(poll_sec)))


def list_outputs(
    limit: int = 20,
    offset: int = 0,
    job_id: str = "",
    engine: str = "",
    recipe_id: str = "",
) -> Dict[str, Any]:
    q: Dict[str, Any] = {
        "limit": max(1, min(1000, int(limit))),
        "offset": max(0, int(offset)),
    }
    if job_id:
        q["jobId"] = job_id
    if engine:
        q["engine"] = engine
    if recipe_id:
        q["recipeId"] = recipe_id
    qs = urllib.parse.urlencode(q)
    return api_request("GET", f"/api/studio/outputs?{qs}")


def submit_job(
    recipe_id: str,
    prompt: Optional[str] = None,
    negative_prompt: Optional[str] = None,
    preset_id: str = "",
    images: Optional[List[str]] = None,
    source_image: Optional[str] = None,
    end_image: Optional[str] = None,
    source_video: Optional[str] = None,
    driving_video: Optional[str] = None,
    extend_video: Optional[str] = None,
    reference_audio: Optional[str] = None,
    videos: Optional[List[str]] = None,
    mask_image: Optional[str] = None,
    mask_prompt: Optional[str] = None,
    loras: Optional[List[Any]] = None,
    diffusion_model: Optional[str] = None,
    ratio: Optional[str] = None,
    width: Optional[int] = None,
    height: Optional[int] = None,
    seed: Optional[int] = None,
    batch: Optional[int] = None,
    gpu_type: str = "",
    channel_id: str = "",
    confirm_paid_gpu: bool = False,
    confirm_payg: bool = False,
    confirm_cold_start: bool = False,
    extra_params: Optional[Dict[str, Any]] = None,
    wait: bool = False,
    wait_timeout_sec: float = 600.0,
    poll_sec: float = 3.0,
) -> Dict[str, Any]:
    recipe = get_recipe(recipe_id)
    params: Dict[str, Any] = {}
    for inp in recipe.get("inputs") or []:
        if "default" in inp and inp["default"] is not None:
            params[inp["key"]] = json.loads(json.dumps(inp["default"]))

    if preset_id:
        matched_preset = None
        for p in recipe.get("presets") or []:
            if p.get("id") == preset_id:
                matched_preset = p
                break
        if matched_preset is None:
            raise StudioAPIError(400, {}, f"配方 {recipe_id} 下未找到预设 {preset_id}")
        params.update(json.loads(json.dumps(matched_preset.get("values") or {})))

    if prompt is not None:
        params["prompt"] = prompt
    if negative_prompt is not None:
        params["negative_prompt"] = negative_prompt
    if diffusion_model:
        params["diffusion_model"] = diffusion_model
    if seed is not None:
        params["seed"] = int(seed)
    if mask_prompt is not None:
        params["mask_prompt"] = mask_prompt

    if images is not None:
        params["images"] = [ensure_studio_image(im) for im in images if str(im).strip()]
    if source_image:
        params["source_image"] = ensure_studio_image(source_image)
    if end_image:
        params["end_image"] = ensure_studio_image(end_image)
    if source_video:
        params["source_video"] = ensure_studio_image(source_video)
    if driving_video:
        params["driving_video"] = ensure_studio_image(driving_video)
    if extend_video:
        params["extend_video"] = ensure_studio_image(extend_video)
    if reference_audio:
        params["reference_audio"] = ensure_studio_image(reference_audio)
    if videos is not None:
        params["videos"] = [ensure_studio_image(v) for v in videos if str(v).strip()]
    if mask_image:
        params["mask_image"] = ensure_studio_image(mask_image)

    if loras is not None:
        params["loras"] = [parse_lora_spec(item) for item in loras]

    engine = str(recipe.get("engine") or "")
    if width is not None and height is not None:
        if engine == "bailian_bl":
            params["size"] = ratio or params.get("size") or f"{int(width)}*{int(height)}"
        else:
            params["ratio"] = "custom"
            params["custom_width"] = _snap_32(int(width))
            params["custom_height"] = _snap_32(int(height))
    elif ratio is not None:
        key = "size" if engine == "bailian_bl" else "ratio"
        params[key] = ratio

    if batch is not None:
        key = "n" if engine == "bailian_bl" else "batch"
        params[key] = int(batch)

    if extra_params:
        for ek, ev in extra_params.items():
            # Also auto-upload any extra single-media/mask/video/audio paths passed in extra_params
            if ek in ("source_image", "end_image", "mask_image", "control_image", "source_video", "driving_video", "extend_video", "reference_audio") and isinstance(ev, str) and ev.strip():
                params[ek] = ensure_studio_image(ev)
            elif ek in ("images", "videos") and isinstance(ev, list):
                params[ek] = [ensure_studio_image(str(x)) for x in ev if str(x).strip()]
            else:
                params[ek] = ev

    payload: Dict[str, Any] = {
        "recipeId": recipe_id,
        "caller": "ai",
        "params": params,
    }
    if engine == "bailian_bl":
        if channel_id:
            payload["channelId"] = channel_id
        if confirm_payg:
            payload["confirmPayg"] = True
    elif engine == "colab_comfy":
        if gpu_type:
            payload["gpuType"] = gpu_type.upper()
        if confirm_paid_gpu:
            payload["confirmPaidGpu"] = True
        if confirm_cold_start:
            payload["confirmColdStart"] = True

    created = api_request("POST", "/api/studio/jobs", body=payload, timeout=60)
    job = created.get("job") or {}
    if not wait or not job.get("id"):
        return created
    return wait_job(str(job["id"]), timeout=wait_timeout_sec, poll_sec=poll_sec)


def reverse_prompt(
    image_path: str,
    channel_id: str = "",
    model: str = "",
    style: str = "",
    extra: str = "",
    gpu_type: str = "",
    async_mode: bool = True,
    timeout: float = 300.0,
) -> Dict[str, Any]:
    managed_path = ensure_studio_image(image_path)
    body: Dict[str, Any] = {"imagePath": managed_path}
    if channel_id:
        body["channelId"] = channel_id
    if model:
        body["model"] = model
    if style:
        body["style"] = style
    if extra:
        body["extra"] = extra
    if gpu_type:
        body["gpuType"] = gpu_type.upper()
    if async_mode and (channel_id.lower() == "colab_gpu" or not channel_id):
        body["async"] = True

    res = api_request("POST", "/api/studio/copilot/reverse-prompt", body=body, timeout=120)
    task = res.get("task")
    if not task:
        return res
    tid = str(task.get("id") or "")
    deadline = time.monotonic() + timeout
    while tid:
        st = str(task.get("status") or "").lower()
        if st == "done" and task.get("result"):
            return task["result"]
        if st in ("failed", "cancelled"):
            raise StudioAPIError(500, task, str(task.get("error") or f"反推任务失败 ({st})"))
        if time.monotonic() >= deadline:
            return {"task": task, "timedOut": True}
        time.sleep(2.0)
        polled = api_request("GET", f"/api/studio/copilot/reverse-prompt/{urllib.parse.quote(tid)}")
        task = polled.get("task") or task
    return res


def enhance_prompt(
    prompt: str,
    channel_id: str = "",
    model: str = "",
    style: str = "",
    extra: str = "",
    recipe_hint: str = "",
    gpu_type: str = "",
    async_mode: bool = True,
    timeout: float = 300.0,
) -> Dict[str, Any]:
    body: Dict[str, Any] = {"prompt": prompt}
    if channel_id:
        body["channelId"] = channel_id
    if model:
        body["model"] = model
    if style:
        body["style"] = style
    if extra:
        body["extra"] = extra
    if recipe_hint:
        body["recipeHint"] = recipe_hint
    if gpu_type:
        body["gpuType"] = gpu_type.upper()
    if async_mode and channel_id.lower() == "colab_gpu":
        body["async"] = True

    res = api_request("POST", "/api/studio/copilot/enhance-prompt", body=body, timeout=120)
    task = res.get("task")
    if not task:
        return res
    tid = str(task.get("id") or "")
    deadline = time.monotonic() + timeout
    while tid:
        st = str(task.get("status") or "").lower()
        if st == "done" and task.get("result"):
            return task["result"]
        if st in ("failed", "cancelled"):
            raise StudioAPIError(500, task, str(task.get("error") or f"润色任务失败 ({st})"))
        if time.monotonic() >= deadline:
            return {"task": task, "timedOut": True}
        time.sleep(2.0)
        polled = api_request("GET", f"/api/studio/copilot/enhance-prompt/{urllib.parse.quote(tid)}")
        task = polled.get("task") or task
    return res


def list_copilot_styles(kind: str = "") -> Dict[str, Any]:
    q = f"?kind={urllib.parse.quote(kind)}" if kind else ""
    return api_request("GET", f"/api/studio/copilot/styles{q}")


def get_runtime_config() -> Dict[str, Any]:
    return api_request("GET", "/api/studio/config")


def import_workflow(
    workflow_json: str = "",
    file_path: str = "",
    image_path: str = "",
    name: str = "",
    family: str = "",
    save: bool = False,
) -> Dict[str, Any]:
    body: Dict[str, Any] = {}
    if file_path:
        p = Path(file_path).expanduser()
        if not p.is_file():
            raise StudioAPIError(400, {}, f"工作流文件不存在: {file_path}")
        if p.suffix.lower() == ".png":
            image_path = str(p)
        else:
            workflow_json = p.read_text(encoding="utf-8")
    if image_path:
        body["imagePath"] = ensure_studio_image(image_path)
    if workflow_json:
        body["workflowJson"] = workflow_json
    if name:
        body["name"] = name
    if family:
        body["family"] = family

    res = api_request("POST", "/api/studio/workflows/inspect", body=body, timeout=45)
    if save and res.get("draftRecipe"):
        saved = api_request("POST", "/api/studio/recipes", body=res["draftRecipe"], timeout=30)
        res["savedRecipe"] = saved.get("recipe")
    return res


def _resolve_view_target(
    output_id: str = "",
    job_id: str = "",
    local_path: str = "",
    index: int = 0,
    prefer_contact_sheet: bool = True,
) -> Tuple[str, Optional[Dict[str, Any]]]:
    lp = (local_path or "").strip()
    if lp:
        return lp, None

    oid = (output_id or "").strip()
    if oid:
        outs = list_outputs(limit=500).get("outputs") or []
        for o in outs:
            if o.get("id") == oid:
                if o.get("localPruned") or not o.get("localPath"):
                    raise StudioAPIError(404, {}, f"作品 {oid} 本机原图已被清理")
                return str(o["localPath"]), o
        raise StudioAPIError(404, {}, f"画廊中未找到作品 ID: {oid}")

    jid = (job_id or "").strip()
    if jid:
        res = get_job(jid)
        job = res.get("job") or {}
        raw_outs = res.get("outputs") or []
        valid = [o for o in raw_outs if not o.get("localPruned") and o.get("localPath") and os.path.isfile(str(o["localPath"]))]
        if not valid:
            raise StudioAPIError(404, {}, f"任务 {jid} 暂无可读取的本地成图（状态：{job.get('status', 'unknown')}）")
        if prefer_contact_sheet and int(index) == 0:
            for o in valid:
                if o.get("kind") == "contact_sheet":
                    return str(o["localPath"]), o
        non_sheets = [o for o in valid if o.get("kind") != "contact_sheet"]
        pool = non_sheets if non_sheets else valid
        idx = max(0, min(int(index), len(pool) - 1))
        chosen = pool[idx]
        return str(chosen["localPath"]), chosen

    recent = list_outputs(limit=10).get("outputs") or []
    for o in recent:
        p = str(o.get("localPath") or "")
        if not o.get("localPruned") and p and os.path.isfile(p):
            return p, o
    raise StudioAPIError(404, {}, "画廊暂无可查看的本地成图")


def _probe_video_info(p: Path) -> Dict[str, Any]:
    info: Dict[str, Any] = {
        "width": 0,
        "height": 0,
        "duration_sec": 0.0,
        "fps": 0.0,
        "has_audio": False,
    }
    try:
        proc = subprocess.run(
            ["ffprobe", "-v", "error", "-print_format", "json", "-show_format", "-show_streams", str(p)],
            capture_output=True,
            text=True,
            timeout=20,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            data = json.loads(proc.stdout)
            fmt = data.get("format") or {}
            try:
                info["duration_sec"] = round(float(fmt.get("duration") or 0.0), 2)
            except Exception:
                pass
            for st in data.get("streams") or []:
                ctype = str(st.get("codec_type") or "").lower()
                if ctype == "audio":
                    info["has_audio"] = True
                elif ctype == "video" and not info["width"]:
                    info["width"] = int(st.get("width") or 0)
                    info["height"] = int(st.get("height") or 0)
                    if not info["duration_sec"]:
                        try:
                            info["duration_sec"] = round(float(st.get("duration") or 0.0), 2)
                        except Exception:
                            pass
                    rfr = str(st.get("avg_frame_rate") or st.get("r_frame_rate") or "")
                    if "/" in rfr:
                        num_s, den_s = rfr.split("/", 1)
                        try:
                            num_f, den_f = float(num_s), float(den_s)
                            if den_f > 0:
                                info["fps"] = round(num_f / den_f, 2)
                        except Exception:
                            pass
    except Exception:
        pass
    return info


def _extract_video_storyboard(p: Path, max_side: int, quality: int) -> Tuple[bytes, Dict[str, Any]]:
    """Extract 4 evenly spaced video frames into a 2x2 JPEG storyboard."""
    vinfo = _probe_video_info(p)
    dur = float(vinfo.get("duration_sec") or 0.0)
    cell_max = max(128, min(1024, max_side // 2))
    fracs = (0.10, 0.35, 0.65, 0.88)

    with tempfile.TemporaryDirectory(prefix="studio_vid_sb_") as tmpd:
        frame_paths: List[Path] = []
        for idx, frac in enumerate(fracs):
            out_f = Path(tmpd) / f"f_{idx}.jpg"
            cmd = ["ffmpeg", "-y", "-v", "error"]
            if dur > 0.25:
                ts = max(0.0, dur * frac)
                cmd.extend(["-ss", f"{ts:.3f}"])
            cmd.extend([
                "-i", str(p),
                "-frames:v", "1",
                "-vf", f"scale=w={cell_max}:h={cell_max}:force_original_aspect_ratio=decrease",
                "-q:v", "3",
                str(out_f),
            ])
            try:
                subprocess.run(cmd, capture_output=True, timeout=25)
            except FileNotFoundError as exc:
                raise StudioAPIError(500, {}, "未找到 ffmpeg，无法抽取视频分镜图") from exc
            if not out_f.is_file() or out_f.stat().st_size == 0:
                if frame_paths:
                    out_f.write_bytes(frame_paths[-1].read_bytes())
                else:
                    subprocess.run(
                        [
                            "ffmpeg", "-y", "-v", "error", "-i", str(p),
                            "-frames:v", "1",
                            "-vf", f"scale=w={cell_max}:h={cell_max}:force_original_aspect_ratio=decrease",
                            "-q:v", "3", str(out_f),
                        ],
                        capture_output=True,
                        timeout=25,
                    )
            if out_f.is_file() and out_f.stat().st_size > 0:
                frame_paths.append(out_f)

        if not frame_paths:
            raise StudioAPIError(500, {}, f"无法从视频中抽取关键帧: {p.name}")
        while len(frame_paths) < 4:
            pad_f = Path(tmpd) / f"f_pad_{len(frame_paths)}.jpg"
            pad_f.write_bytes(frame_paths[-1].read_bytes())
            frame_paths.append(pad_f)

        sent_w = 0
        sent_h = 0
        encoded_bytes: bytes
        try:
            from PIL import Image  # type: ignore

            imgs = []
            for fp in frame_paths[:4]:
                with Image.open(fp) as im:
                    imgs.append(im.convert("RGB"))
            cw = max(im.width for im in imgs)
            ch = max(im.height for im in imgs)
            canvas = Image.new("RGB", (cw * 2, ch * 2), (16, 16, 20))
            positions = [(0, 0), (cw, 0), (0, ch), (cw, ch)]
            for im, (px, py) in zip(imgs, positions):
                ox = px + (cw - im.width) // 2
                oy = py + (ch - im.height) // 2
                canvas.paste(im, (ox, oy))
            sent_w, sent_h = canvas.size
            buf = io.BytesIO()
            canvas.save(buf, format="JPEG", quality=quality, optimize=True)
            encoded_bytes = buf.getvalue()
        except ImportError:
            grid_f = Path(tmpd) / "grid.jpg"
            proc = subprocess.run(
                [
                    "ffmpeg", "-y", "-v", "error",
                    "-i", str(frame_paths[0]), "-i", str(frame_paths[1]),
                    "-i", str(frame_paths[2]), "-i", str(frame_paths[3]),
                    "-filter_complex", "[0:v][1:v]hstack=inputs=2[top];[2:v][3:v]hstack=inputs=2[bot];[top][bot]vstack=inputs=2[v]",
                    "-map", "[v]", "-frames:v", "1", "-q:v", "3", str(grid_f),
                ],
                capture_output=True,
                timeout=25,
            )
            if proc.returncode != 0 or not grid_f.is_file():
                raise StudioAPIError(500, {}, f"合成视频 2×2 分镜失败: {p.name}")
            encoded_bytes = grid_f.read_bytes()

    vinfo["sent_w"] = sent_w
    vinfo["sent_h"] = sent_h
    return encoded_bytes, vinfo


def _probe_audio_info(p: Path) -> Dict[str, Any]:
    info: Dict[str, Any] = {
        "duration_sec": 0.0,
        "sample_rate": 0,
        "channels": 0,
        "codec": "",
    }
    try:
        proc = subprocess.run(
            [
                "ffprobe", "-v", "error", "-select_streams", "a:0",
                "-show_entries", "stream=codec_name,sample_rate,channels:format=duration",
                "-of", "json", str(p),
            ],
            capture_output=True,
            text=True,
            timeout=15,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            data = json.loads(proc.stdout)
            try:
                info["duration_sec"] = round(float((data.get("format") or {}).get("duration") or 0.0), 2)
            except Exception:
                pass
            streams = data.get("streams") or []
            if streams:
                st = streams[0]
                info["codec"] = str(st.get("codec_name") or "").strip()
                info["channels"] = int(st.get("channels") or 0)
                try:
                    info["sample_rate"] = int(st.get("sample_rate") or 0)
                except Exception:
                    info["sample_rate"] = 0
    except Exception:
        pass
    return info


def view_image(
    output_id: str = "",
    job_id: str = "",
    local_path: str = "",
    index: int = 0,
    prefer_contact_sheet: bool = True,
    max_size: int = 1024,
    quality: int = 85,
) -> Dict[str, Any]:
    """Load a generated image, render a 2x2 storyboard JPEG for a video, or inspect audio metadata."""
    target_path, out_meta = _resolve_view_target(
        output_id=output_id,
        job_id=job_id,
        local_path=local_path,
        index=index,
        prefer_contact_sheet=prefer_contact_sheet,
    )
    p = Path(target_path).expanduser().resolve()
    if not p.is_file():
        raise StudioAPIError(404, {}, f"媒体文件不存在: {target_path}")
    ext = p.suffix.lower()
    if ext not in MEDIA_EXTS:
        raise StudioAPIError(400, {}, f"仅支持查看图片、视频或音频，当前为: {p.suffix}")

    if ext in AUDIO_EXTS or (out_meta and out_meta.get("kind") == "audio"):
        ainfo = _probe_audio_info(p)
        res: Dict[str, Any] = {
            "localPath": str(p),
            "filename": p.name,
            "mediaType": "audio",
            "storyboard": False,
            "mimeType": mimetypes.guess_type(p.name)[0] or "audio/mpeg",
            "sizeBytes": p.stat().st_size,
            "durationSec": ainfo.get("duration_sec", 0.0),
            "sampleRate": ainfo.get("sample_rate", 0),
            "channels": ainfo.get("channels", 0),
            "codec": ainfo.get("codec", ""),
        }
        if out_meta:
            meta_obj = out_meta.get("meta")
            if isinstance(meta_obj, str):
                try:
                    meta_obj = json.loads(meta_obj)
                except Exception:
                    pass
            res["output"] = {
                "id": out_meta.get("id"),
                "jobId": out_meta.get("jobId"),
                "kind": out_meta.get("kind"),
                "seed": out_meta.get("seed"),
                "elapsedSec": out_meta.get("elapsedSec"),
                "meta": meta_obj,
            }
        return res

    clamped_max = max(256, min(2048, int(max_size or 1024)))
    clamped_q = max(50, min(95, int(quality or 85)))
    is_vid = ext in VIDEO_EXTS

    orig_w = 0
    orig_h = 0
    sent_w = 0
    sent_h = 0
    mime_type = mimetypes.guess_type(p.name)[0] or "image/png"
    vinfo: Optional[Dict[str, Any]] = None
    encoded_bytes: bytes

    if is_vid:
        encoded_bytes, vinfo = _extract_video_storyboard(p, clamped_max, clamped_q)
        orig_w = int(vinfo.get("width") or 0)
        orig_h = int(vinfo.get("height") or 0)
        sent_w = int(vinfo.get("sent_w") or 0)
        sent_h = int(vinfo.get("sent_h") or 0)
        mime_type = "image/jpeg"
    else:
        try:
            from PIL import Image, ImageOps  # type: ignore

            with Image.open(p) as raw_im:
                im = ImageOps.exif_transpose(raw_im)
                orig_w, orig_h = im.size
                has_alpha = im.mode in ("RGBA", "LA") or ("transparency" in im.info)
                if has_alpha:
                    rgba = im.convert("RGBA")
                    rgba.thumbnail((clamped_max, clamped_max), Image.Resampling.LANCZOS)
                    sent_w, sent_h = rgba.size
                    alpha_min = rgba.getchannel("A").getextrema()[0]
                    if alpha_min < 250:
                        buf = io.BytesIO()
                        rgba.save(buf, format="PNG", optimize=True)
                        encoded_bytes = buf.getvalue()
                        mime_type = "image/png"
                    else:
                        buf = io.BytesIO()
                        rgba.convert("RGB").save(buf, format="JPEG", quality=clamped_q, optimize=True)
                        encoded_bytes = buf.getvalue()
                        mime_type = "image/jpeg"
                else:
                    rgb = im.convert("RGB")
                    rgb.thumbnail((clamped_max, clamped_max), Image.Resampling.LANCZOS)
                    sent_w, sent_h = rgb.size
                    buf = io.BytesIO()
                    rgb.save(buf, format="JPEG", quality=clamped_q, optimize=True)
                    encoded_bytes = buf.getvalue()
                    mime_type = "image/jpeg"
        except ImportError:
            raw_bytes = p.read_bytes()
            if len(raw_bytes) > 4 * 1024 * 1024:
                raise StudioAPIError(400, {}, "未安装 Pillow 且原图超过 4MB，无法压缩回传")
            encoded_bytes = raw_bytes

    res: Dict[str, Any] = {
        "localPath": str(p),
        "mediaType": "video" if is_vid else "image",
        "storyboard": bool(is_vid),
        "origWidth": orig_w,
        "origHeight": orig_h,
        "sentWidth": sent_w,
        "sentHeight": sent_h,
        "mimeType": mime_type,
        "sizeBytes": len(encoded_bytes),
        "dataBase64": base64.b64encode(encoded_bytes).decode("ascii"),
    }
    if vinfo:
        res["durationSec"] = vinfo.get("duration_sec", 0.0)
        res["fps"] = vinfo.get("fps", 0.0)
        res["hasAudio"] = bool(vinfo.get("has_audio", False))
    if out_meta:
        meta_obj = out_meta.get("meta")
        if isinstance(meta_obj, str):
            try:
                meta_obj = json.loads(meta_obj)
            except Exception:
                pass
        res["output"] = {
            "id": out_meta.get("id"),
            "jobId": out_meta.get("jobId"),
            "kind": out_meta.get("kind"),
            "seed": out_meta.get("seed"),
            "elapsedSec": out_meta.get("elapsedSec"),
            "meta": meta_obj,
        }
    return res


def _print_json(data: Any) -> None:
    print(json.dumps(data, ensure_ascii=False, indent=2))


def main(argv: Optional[List[str]] = None) -> int:
    parser = argparse.ArgumentParser(
        prog="grock_studio.py",
        description="Control Grock AI Studio via official HTTP API (/api/studio/*).",
    )
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_st = sub.add_parser("status", help="Show Studio settings, AI guardrails, GPU leases, and Bailian channels")
    p_st.add_argument("--refresh", action="store_true")

    p_rec = sub.add_parser("recipes", help="List Studio recipes")
    p_rec.add_argument("--category", default="", help="Filter: generate | edit | video | tools")
    p_rec.add_argument("--engine", default="", help="Filter: bailian_bl | colab_comfy")
    p_rec.add_argument("--full", action="store_true")

    p_get_rec = sub.add_parser("recipe", help="Show one recipe schema")
    p_get_rec.add_argument("recipe_id")

    p_ast = sub.add_parser("assets", help="Search same-family models / LoRAs / upscalers")
    p_ast.add_argument("--family", default="")
    p_ast.add_argument("--role", default="")
    p_ast.add_argument("--search", default="")
    p_ast.add_argument("--limit", type=int, default=40)
    p_ast.add_argument("--refresh", action="store_true")

    p_up = sub.add_parser("upload", help="Upload a local image or video to Studio")
    p_up.add_argument("file_path")

    for cmd_name in ("run", "generate"):
        p_run = sub.add_parser(cmd_name, help="Submit an AI Studio image or video job")
        p_run.add_argument("recipe_id")
        p_run.add_argument("--prompt", default=None)
        p_run.add_argument("--negative-prompt", default=None)
        p_run.add_argument("--preset", default="")
        p_run.add_argument("--image", dest="images", action="append", default=None)
        p_run.add_argument("--source-image", default=None)
        p_run.add_argument("--end-image", default=None)
        p_run.add_argument("--source-video", default=None)
        p_run.add_argument("--driving-video", default=None)
        p_run.add_argument("--extend-video", default=None)
        p_run.add_argument("--reference-audio", default=None)
        p_run.add_argument("--video", dest="videos", action="append", default=None)
        p_run.add_argument("--mask-image", default=None)
        p_run.add_argument("--mask-prompt", default=None)
        p_run.add_argument("--lora", dest="loras", action="append", default=None, help="name[:strength[:clip]]")
        p_run.add_argument("--model", dest="diffusion_model", default=None)
        p_run.add_argument("--ratio", default=None)
        p_run.add_argument("--width", type=int, default=None)
        p_run.add_argument("--height", type=int, default=None)
        p_run.add_argument("--seed", type=int, default=None)
        p_run.add_argument("--batch", type=int, default=None)
        p_run.add_argument("--gpu", default="")
        p_run.add_argument("--channel", default="")
        p_run.add_argument("--confirm-paid-gpu", action="store_true")
        p_run.add_argument("--confirm-payg", action="store_true")
        p_run.add_argument("--confirm-cold-start", action="store_true")
        p_run.add_argument("--param", action="append", default=[], help="Extra key=value or JSON literal")
        p_run.add_argument("--wait", action="store_true")
        p_run.add_argument("--timeout", type=float, default=600.0)

    p_job = sub.add_parser("job", help="Get job status and outputs")
    p_job.add_argument("job_id")
    p_job.add_argument("--wait", action="store_true")
    p_job.add_argument("--timeout", type=float, default=600.0)

    p_jobs = sub.add_parser("jobs", help="List recent jobs")
    p_jobs.add_argument("--limit", type=int, default=15)

    p_can = sub.add_parser("cancel", help="Cancel a queued/running job")
    p_can.add_argument("job_id")

    p_out = sub.add_parser("outputs", help="List gallery outputs")
    p_out.add_argument("--limit", type=int, default=20)
    p_out.add_argument("--offset", type=int, default=0)
    p_out.add_argument("--job-id", default="")
    p_out.add_argument("--engine", default="")
    p_out.add_argument("--recipe-id", default="")

    p_rev = sub.add_parser("reverse", help="Reverse-engineer prompt from an image")
    p_rev.add_argument("image_path")
    p_rev.add_argument("--channel", default="")
    p_rev.add_argument("--model", default="")
    p_rev.add_argument("--style", default="")
    p_rev.add_argument("--extra", default="")
    p_rev.add_argument("--gpu", default="")
    p_rev.add_argument("--sync", action="store_true")

    p_enh = sub.add_parser("enhance", help="Enhance or translate an image prompt")
    p_enh.add_argument("prompt")
    p_enh.add_argument("--channel", default="")
    p_enh.add_argument("--model", default="")
    p_enh.add_argument("--style", default="", help="zh_rich|en_natural|detail_light|concise|h3_video|h3_ref2va (or custom ID from `styles`)")
    p_enh.add_argument("--extra", default="")
    p_enh.add_argument("--recipe-hint", default="")
    p_enh.add_argument("--gpu", default="")

    p_sty = sub.add_parser("styles", help="List hot-loaded prompt enhance/reverse templates")
    p_sty.add_argument("--kind", default="", choices=["", "enhance", "reverse"])

    sub.add_parser("config", help="Show hot-loaded Studio runtime config (GPUs, Bailian & local model lists)")

    p_imp = sub.add_parser("import-workflow", help="Inspect/import ComfyUI API JSON or PNG metadata")
    p_imp.add_argument("--file", default="")
    p_imp.add_argument("--image", default="")
    p_imp.add_argument("--name", default="")
    p_imp.add_argument("--family", default="")
    p_imp.add_argument("--save", action="store_true")

    p_view = sub.add_parser("view-image", help="Prepare/inspect a generated image (optionally emit base64)")
    p_view.add_argument("--output-id", default="")
    p_view.add_argument("--job-id", default="")
    p_view.add_argument("--path", default="")
    p_view.add_argument("--index", type=int, default=0)
    p_view.add_argument("--no-contact-sheet", action="store_true")
    p_view.add_argument("--max-size", type=int, default=1024)
    p_view.add_argument("--raw-b64", action="store_true")

    args = parser.parse_args(argv)
    try:
        if args.cmd == "status":
            _print_json(get_status(refresh=args.refresh))
        elif args.cmd == "recipes":
            _print_json({"recipes": list_recipes(category=args.category, engine=args.engine, full=args.full)})
        elif args.cmd == "recipe":
            _print_json({"recipe": get_recipe(args.recipe_id)})
        elif args.cmd == "assets":
            _print_json(list_assets(family=args.family, role=args.role, search=args.search, limit=args.limit, refresh=args.refresh))
        elif args.cmd == "upload":
            _print_json(upload_image(args.file_path))
        elif args.cmd in ("run", "generate"):
            extra_map: Dict[str, Any] = {}
            for kv in args.param:
                if "=" not in kv:
                    raise StudioAPIError(400, {}, f"无效的 --param '{kv}'，应为 key=value")
                pk, pv = kv.split("=", 1)
                pk = pk.strip()
                try:
                    extra_map[pk] = json.loads(pv)
                except Exception:
                    extra_map[pk] = pv
            res = submit_job(
                recipe_id=args.recipe_id,
                prompt=args.prompt,
                negative_prompt=args.negative_prompt,
                preset_id=args.preset,
                images=args.images,
                source_image=args.source_image,
                end_image=args.end_image,
                source_video=args.source_video,
                driving_video=args.driving_video,
                extend_video=args.extend_video,
                reference_audio=args.reference_audio,
                videos=args.videos,
                mask_image=args.mask_image,
                mask_prompt=args.mask_prompt,
                loras=args.loras,
                diffusion_model=args.diffusion_model,
                ratio=args.ratio,
                width=args.width,
                height=args.height,
                seed=args.seed,
                batch=args.batch,
                gpu_type=args.gpu,
                channel_id=args.channel,
                confirm_paid_gpu=args.confirm_paid_gpu,
                confirm_payg=args.confirm_payg,
                confirm_cold_start=args.confirm_cold_start,
                extra_params=extra_map or None,
                wait=args.wait,
                wait_timeout_sec=args.timeout,
            )
            _print_json(res)
        elif args.cmd == "job":
            _print_json(wait_job(args.job_id, timeout=args.timeout) if args.wait else get_job(args.job_id))
        elif args.cmd == "jobs":
            _print_json({"jobs": list_jobs(limit=args.limit)})
        elif args.cmd == "cancel":
            _print_json(cancel_job(args.job_id))
        elif args.cmd == "outputs":
            _print_json(
                list_outputs(
                    limit=args.limit,
                    offset=args.offset,
                    job_id=args.job_id,
                    engine=args.engine,
                    recipe_id=args.recipe_id,
                )
            )
        elif args.cmd == "reverse":
            _print_json(
                reverse_prompt(
                    args.image_path,
                    channel_id=args.channel,
                    model=args.model,
                    style=args.style,
                    extra=args.extra,
                    gpu_type=args.gpu,
                    async_mode=not args.sync,
                )
            )
        elif args.cmd == "enhance":
            _print_json(
                enhance_prompt(
                    args.prompt,
                    channel_id=args.channel,
                    model=args.model,
                    style=args.style,
                    extra=args.extra,
                    recipe_hint=args.recipe_hint,
                    gpu_type=args.gpu,
                )
            )
        elif args.cmd == "styles":
            _print_json(list_copilot_styles(kind=args.kind))
        elif args.cmd == "config":
            _print_json(get_runtime_config())
        elif args.cmd == "import-workflow":
            _print_json(
                import_workflow(
                    file_path=args.file,
                    image_path=args.image,
                    name=args.name,
                    family=args.family,
                    save=args.save,
                )
            )
        elif args.cmd == "view-image":
            res = view_image(
                output_id=args.output_id,
                job_id=args.job_id,
                local_path=args.path,
                index=args.index,
                prefer_contact_sheet=not args.no_contact_sheet,
                max_size=args.max_size,
            )
            if not args.raw_b64:
                res = dict(res)
                res.pop("dataBase64", None)
            _print_json(res)
        return 0
    except StudioAPIError as e:
        sys.stderr.write(json.dumps(e.to_dict(), ensure_ascii=False, indent=2) + "\n")
        return 2 if e.status in (403, 409) else 1


if __name__ == "__main__":
    raise SystemExit(main())
