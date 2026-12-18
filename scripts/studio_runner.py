#!/usr/bin/env python3
"""
Grock Studio deterministic execution runner.

Supports two config-driven image generation engines:
  1. `bailian_bl`: Aliyun Bailian CLI (`bl`) across swas / token-plan / default profiles
  2. `colab_comfy`: Google Colab GPU + ComfyUI backed by /root/comfy-asset-hub

Emits one JSON object per line (JSONL) on stdout during `run`:
  stage | progress | lease_update | warning | output_ready | done | error
"""

import argparse
import copy
import fcntl
import json
import math
import os
import random
import re
import select
import shutil
import signal
import struct
import subprocess
import sys
import tempfile
import time
import urllib.parse
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

ALL_PROXY_ENV_KEYS = ("ALL_PROXY", "all_proxy")
LOOPBACK_PROXY_ENV_KEYS = (
    "ALL_PROXY",
    "all_proxy",
    "HTTP_PROXY",
    "http_proxy",
    "HTTPS_PROXY",
    "https_proxy",
)
# Retained for test compatibility; strip_proxy_env strips ALL_PROXY/all_proxy only
# so split-routing HTTP_PROXY/HTTPS_PROXY (127.0.0.1:10808) remains intact for Colab.
PROXY_ENV_KEYS = ALL_PROXY_ENV_KEYS

MINT_GDRIVE_SCRIPT = "/root/.gemini/antigravity-cli/skills/colab-comfyui-workflow/scripts/mint_gdrive_manifest.py"
QUARK_DRIVE_SCRIPT = "/root/.gemini/antigravity-cli/skills/quarkclouddrive/scripts/quark-drive.cjs"
DEFAULT_ASSET_HUB_DIR = "/root/comfy-asset-hub"
DEFAULT_HF_TOKEN_PATH = os.path.expanduser("~/.cache/huggingface/token")
TIER3_DIRECT_UPLOAD_LIMIT_BYTES = 512 * 1024 * 1024
LLAMA_CPP_TAG = "b13335"
LLAMA_CPP_BIN_URL = f"https://github.com/ggml-org/llama.cpp/releases/download/{LLAMA_CPP_TAG}/llama-{LLAMA_CPP_TAG}-bin-ubuntu-cuda-12.8-x64.tar.gz"
LLAMA_CPP_CUDART_URL = f"https://github.com/ggml-org/llama.cpp/releases/download/{LLAMA_CPP_TAG}/cudart-llama-{LLAMA_CPP_TAG}-bin-ubuntu-cuda-12.8-x64.tar.gz"
DEFAULT_COLAB_VLM_MODEL = "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf"
LLAMA_SERVER_PORT = 8189
LLAMA_IDLE_TIMEOUT_SEC = 180

TELA_INSTALL_URL = "https://raw.githubusercontent.com/sfumato-ai/tela/main/install.sh"
TELA_SUPPORTED_GPUS = ("L4", "G4")
TELA_SUPPORTED_RECIPES = (
    "colab_minimax_h3",
    "colab_minimax_h3_video",
    "colab_minimax_h3_r2v",
    "colab_minimax_h3_dub",
    "colab_viggle_remake",
    "colab_ideogram46",
    "colab_seedvr2_upscale",
    "colab_relayvsr_upscale",
)
TELA_MODELS_DIR = "/content/studio_models"

ROLE_TO_SUBDIR = {
    "diffusion_model": "diffusion_models",
    "checkpoint": "checkpoints",
    "lora": "loras",
    "text_encoder": "text_encoders",
    "vae": "vae",
    "llm_vlm": "text_encoders",
    "upscaler": "upscale_models",
    "upscaler_diffusion": "diffusion_models",
    "latent_upscaler": "latent_upscale_models",
    "controlnet": "controlnet",
    "clip_vision": "clip_vision",
    "style_model": "style_models",
    "sam": "sams",
    "ultralytics": "ultralytics",
    "facerestore": "facerestore_models",
    "birefnet": "birefnet",
}

NODE_ASSET_FIELDS = (
    ("UNETLoader", "unet_name", "diffusion_models"),
    ("CheckpointLoaderSimple", "ckpt_name", "checkpoints"),
    ("CLIPLoader", "clip_name", "text_encoders"),
    ("DualCLIPLoader", "clip_name1", "text_encoders"),
    ("DualCLIPLoader", "clip_name2", "text_encoders"),
    ("VAELoader", "vae_name", "vae"),
    ("LoraLoaderModelOnly", "lora_name", "loras"),
    ("LoraLoaderBypassModelOnly", "lora_name", "loras"),
    ("LoraLoader", "lora_name", "loras"),
    ("UpscaleModelLoader", "model_name", "upscale_models"),
    ("LatentUpscaleModelLoader", "model_name", "latent_upscale_models"),
    ("ControlNetLoader", "control_net_name", "controlnet"),
    ("CLIPVisionLoader", "clip_name", "clip_vision"),
    ("StyleModelLoader", "style_model_name", "style_models"),
    ("SAMLoader", "model_name", "sams"),
    ("UltralyticsDetectorProvider", "model_name", "ultralytics"),
    ("FaceRestoreModelLoader", "model_name", "facerestore_models"),
    ("BiRefNetModelLoader", "model_name", "birefnet"),
)

SINGLE_MEDIA_PARAM_KEYS = (
    "source_image",
    "end_image",
    "mask_image",
    "control_image",
    "source_video",
    "driving_video",
    "extend_video",
    "reference_audio",
)
SINGLE_IMAGE_PARAM_KEYS = SINGLE_MEDIA_PARAM_KEYS
VIDEO_EXTS = (".mp4", ".mov", ".webm", ".mkv", ".m4v")
AUDIO_EXTS = (".mp3", ".wav", ".flac", ".ogg", ".m4a", ".aac", ".opus")


def emit(event: str, **fields: Any) -> None:
    payload = {"event": event}
    payload.update(fields)
    sys.stdout.write(json.dumps(payload, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def strip_proxy_env(base_env: Optional[Dict[str, str]] = None) -> Dict[str, str]:
    env = dict(os.environ if base_env is None else base_env)
    for k in ALL_PROXY_ENV_KEYS:
        env.pop(k, None)
    return env


def strip_all_proxies(base_env: Optional[Dict[str, str]] = None) -> Dict[str, str]:
    env = dict(os.environ if base_env is None else base_env)
    for k in LOOPBACK_PROXY_ENV_KEYS:
        env.pop(k, None)
    return env


def is_loopback_url(raw_url: str) -> bool:
    raw = (raw_url or "").strip()
    if not raw:
        return False
    try:
        host = (urllib.parse.urlparse(raw).hostname or "").lower()
    except Exception:
        return False
    return host in ("127.0.0.1", "localhost", "::1")


def build_bailian_env(channel_id: str, base_url: str, base_env: Optional[Dict[str, str]] = None) -> Dict[str, str]:
    env = dict(os.environ if base_env is None else base_env)
    env["BAILIAN_CALLER_TYPE"] = "script"
    env["BAILIAN_CALLER_NAME"] = "grock-gateway"
    env["NO_COLOR"] = "1"
    # Prevent ambient env vars from overriding --config <channel_id>.
    env.pop("DASHSCOPE_API_KEY", None)
    env.pop("DASHSCOPE_BASE_URL", None)
    if is_loopback_url(base_url) or channel_id == "swas":
        env = strip_all_proxies(env)
        env["NO_PROXY"] = "127.0.0.1,localhost"
        env["no_proxy"] = "127.0.0.1,localhost"
    return env


def build_rclone_env(base_env: Optional[Dict[str, str]] = None) -> Dict[str, str]:
    env = strip_proxy_env(base_env)
    # Keep HTTP_PROXY/HTTPS_PROXY for gdrive:, bypass proxy for local OpenList WebDAV (127.0.0.1:5244).
    existing_no = [x.strip() for x in (env.get("NO_PROXY") or env.get("no_proxy") or "").split(",") if x.strip()]
    for host in ("127.0.0.1", "localhost", "::1"):
        if host not in existing_no:
            existing_no.append(host)
    joined = ",".join(existing_no)
    env["NO_PROXY"] = joined
    env["no_proxy"] = joined
    return env


TRANSIENT_COLAB_MARKERS = (
    "connection was lost",
    "connection aborted",
    "timeouterror",
    "timed out",
    "connectionreseterror",
    "remotedisconnected",
    "brokenpipeerror",
    "eof occurred",
    "502",
    "503",
    "504",
)


def _is_transient_colab_error(text: str) -> bool:
    low = (text or "").lower()
    return any(m in low for m in TRANSIENT_COLAB_MARKERS)


def _kill_proc_group(proc: Optional[subprocess.Popen]) -> None:
    if proc is None:
        return
    try:
        if proc.poll() is not None:
            return
        pgid = os.getpgid(proc.pid)
        os.killpg(pgid, signal.SIGTERM)
        try:
            proc.wait(timeout=2)
        except Exception:
            os.killpg(pgid, signal.SIGKILL)
            try:
                proc.wait(timeout=2)
            except Exception:
                pass
    except (ProcessLookupError, OSError):
        try:
            proc.kill()
        except Exception:
            pass


def is_valid_safetensors(path: str, min_bytes: int = 65536) -> Tuple[bool, str]:
    if not os.path.exists(path):
        return False, "file missing"
    sz = os.path.getsize(path)
    if sz < min_bytes:
        return False, f"file too small ({sz} bytes < {min_bytes})"
    try:
        with open(path, "rb") as f:
            hdr = f.read(8)
            if len(hdr) != 8:
                return False, "truncated 8-byte header"
            hdr_len = struct.unpack("<Q", hdr)[0]
            if hdr_len <= 0 or hdr_len >= sz or hdr_len > 64 * 1024 * 1024:
                return False, f"invalid safetensors header length {hdr_len}"
            raw_json = f.read(hdr_len)
            if len(raw_json) != hdr_len:
                return False, "truncated safetensors JSON header"
            json.loads(raw_json.decode("utf-8"))
        return True, f"ok ({sz} bytes)"
    except Exception as exc:
        return False, f"corrupt safetensors header: {exc}"


def get_image_size(path: str) -> Tuple[int, int]:
    try:
        from PIL import Image

        with Image.open(path) as im:
            return int(im.width), int(im.height)
    except Exception:
        pass
    try:
        with open(path, "rb") as f:
            head = f.read(24)
            if len(head) >= 24 and head[:8] == b"\x89PNG\r\n\x1a\n":
                w, h = struct.unpack(">II", head[16:24])
                return int(w), int(h)
    except Exception:
        pass
    return 0, 0


def is_video_path(path: str) -> bool:
    return str(path or "").strip().lower().endswith(VIDEO_EXTS)


def is_audio_path(path: str) -> bool:
    return str(path or "").strip().lower().endswith(AUDIO_EXTS)


def probe_audio_meta(path: str) -> Dict[str, Any]:
    out: Dict[str, Any] = {
        "duration_sec": 0.0,
        "sample_rate": 0,
        "channels": 0,
        "codec": "",
    }
    if not path or not os.path.isfile(path):
        return out
    try:
        p = subprocess.run(
            [
                "ffprobe",
                "-v",
                "error",
                "-select_streams",
                "a:0",
                "-show_entries",
                "stream=codec_name,sample_rate,channels:format=duration",
                "-of",
                "json",
                path,
            ],
            capture_output=True,
            text=True,
            timeout=8,
        )
        if p.returncode != 0 or not p.stdout:
            return out
        info = json.loads(p.stdout)
        dur = float((info.get("format") or {}).get("duration") or 0.0)
        if dur > 0:
            out["duration_sec"] = round(dur, 2)
        streams = info.get("streams") or []
        if streams:
            st = streams[0]
            out["codec"] = str(st.get("codec_name") or "").strip()
            out["channels"] = int(st.get("channels") or 0)
            try:
                out["sample_rate"] = int(st.get("sample_rate") or 0)
            except Exception:
                out["sample_rate"] = 0
    except Exception:
        pass
    return out


def _parse_ffprobe_rate(raw: str) -> float:
    s = str(raw or "").strip()
    if not s or s == "0/0":
        return 0.0
    if "/" in s:
        a, b = s.split("/", 1)
        try:
            den = float(b)
            return round(float(a) / den, 2) if den > 0 else 0.0
        except Exception:
            return 0.0
    try:
        return round(float(s), 2)
    except Exception:
        return 0.0


def probe_video_meta(path: str) -> Dict[str, Any]:
    out: Dict[str, Any] = {
        "width": 0,
        "height": 0,
        "duration_sec": 0.0,
        "fps": 0.0,
        "frame_count": 0,
        "has_audio": False,
    }
    if not path or not os.path.isfile(path):
        return out
    try:
        p = subprocess.run(
            [
                "ffprobe",
                "-v",
                "error",
                "-show_entries",
                "format=duration:stream=codec_type,width,height,avg_frame_rate,r_frame_rate,nb_frames",
                "-of",
                "json",
                path,
            ],
            capture_output=True,
            text=True,
            timeout=8,
        )
        if p.returncode != 0 or not p.stdout:
            return out
        info = json.loads(p.stdout)
        dur = float((info.get("format") or {}).get("duration") or 0.0)
        if dur > 0:
            out["duration_sec"] = round(dur, 2)
        for st in info.get("streams") or []:
            ctype = str(st.get("codec_type") or "")
            if ctype == "audio":
                out["has_audio"] = True
            elif ctype == "video" and out["width"] == 0:
                out["width"] = int(st.get("width") or 0)
                out["height"] = int(st.get("height") or 0)
                fps = _parse_ffprobe_rate(st.get("avg_frame_rate") or "") or _parse_ffprobe_rate(st.get("r_frame_rate") or "")
                if fps > 0:
                    out["fps"] = fps
                try:
                    nbf = int(st.get("nb_frames") or 0)
                except Exception:
                    nbf = 0
                if nbf <= 0 and out["duration_sec"] > 0 and out["fps"] > 0:
                    nbf = int(round(out["duration_sec"] * out["fps"]))
                out["frame_count"] = max(0, nbf)
    except Exception:
        pass
    return out


def make_contact_sheet(image_paths: List[str], out_path: str, cols: int = 2) -> Optional[Tuple[int, int, int]]:
    valid = [p for p in image_paths if os.path.isfile(p)]
    if len(valid) < 2:
        return None
    try:
        from PIL import Image, ImageOps
    except Exception:
        return None

    tile_w, tile_h = 720, 720
    pad = 16
    rows = math.ceil(len(valid) / max(1, cols))
    canvas_w = cols * tile_w + (cols + 1) * pad
    canvas_h = rows * tile_h + (rows + 1) * pad
    sheet = Image.new("RGB", (canvas_w, canvas_h), (14, 14, 18))

    for idx, p in enumerate(valid):
        r = idx // cols
        c = idx % cols
        x0 = pad + c * (tile_w + pad)
        y0 = pad + r * (tile_h + pad)
        with Image.open(p) as im:
            rgb = im.convert("RGB")
            fitted = ImageOps.contain(rgb, (tile_w, tile_h), method=Image.Resampling.LANCZOS)
            dx = x0 + (tile_w - fitted.width) // 2
            dy = y0 + (tile_h - fitted.height) // 2
            sheet.paste(fitted, (dx, dy))

    os.makedirs(os.path.dirname(out_path), exist_ok=True)
    sheet.save(out_path, format="JPEG", quality=90, optimize=True)
    return sheet.width, sheet.height, os.path.getsize(out_path)


def load_catalog_index(hub_dir: Optional[str] = None) -> Dict[str, Any]:
    root = (hub_dir or os.environ.get("GROCK_ASSET_HUB_DIR") or DEFAULT_ASSET_HUB_DIR).strip()
    idx_path = os.path.join(root, "catalog", "index.json")
    if not os.path.exists(idx_path):
        return {"families": {}, "models": [], "download_sources": {}}
    with open(idx_path, "r", encoding="utf-8") as f:
        return json.load(f)


def resolve_asset_source(index_doc: Dict[str, Any], filename: str, fallback_subdir: str = "") -> Optional[Dict[str, Any]]:
    raw_fn = (filename or "").strip()
    if not raw_fn:
        return None
    fn = raw_fn.replace("\\", "/")
    fn_base = os.path.basename(fn)
    candidates = [fn] if fn_base == fn else [fn, fn_base]

    matched_model = None
    for cand in candidates:
        for m in index_doc.get("models", []):
            if m.get("canonical_filename") == cand or cand in (m.get("aliases") or []):
                matched_model = m
                break
        if matched_model is not None:
            break
    if matched_model is None:
        for cand in candidates:
            cand_lower = cand.lower()
            for m in index_doc.get("models", []):
                cf = (m.get("canonical_filename") or "").lower()
                aliases = [a.lower() for a in (m.get("aliases") or [])]
                if cf == cand_lower or cand_lower in aliases:
                    matched_model = m
                    break
            if matched_model is not None:
                break

    dl_sources = index_doc.get("download_sources") or {}
    dl_hit = None
    for cand in candidates:
        dl_hit = dl_sources.get(cand)
        if dl_hit is not None:
            break
        cand_lower = cand.lower()
        for k, v in dl_sources.items():
            if k.lower() == cand_lower:
                dl_hit = v
                break
        if dl_hit is not None:
            break

    if matched_model is None and dl_hit is None:
        return None

    m = matched_model or {}
    sources = m.get("sources") or {}
    role = m.get("role") or (dl_hit or {}).get("role") or "model_other"
    subdir = fallback_subdir or (dl_hit or {}).get("subdir") or ROLE_TO_SUBDIR.get(role, "")
    remote_url = m.get("verified_download_url") or sources.get("remote_url") or (dl_hit or {}).get("url") or ""
    gdrive_paths = list(sources.get("gdrive") or [])
    quark_paths = list(sources.get("quark") or [])

    pref = m.get("preferred_source") or ""
    if not pref:
        if remote_url:
            pref = "tier1_url"
        elif gdrive_paths:
            pref = "tier2_gdrive"
        elif quark_paths:
            pref = "tier3_quark"

    return {
        "id": m.get("id") or "",
        "filename": fn,
        "canonical_filename": m.get("canonical_filename") or fn,
        "family": m.get("family") or (dl_hit or {}).get("family") or "",
        "role": role,
        "subdir": subdir,
        "size_bytes": int(m.get("size_bytes") or (dl_hit or {}).get("size_bytes") or 0),
        "preferred_source": pref,
        "remote_url": remote_url,
        "requires_hf_token": bool(m.get("requires_hf_token") or (dl_hit or {}).get("requires_hf_token")),
        "gdrive_paths": gdrive_paths,
        "quark_paths": quark_paths,
    }


def gdrive_target_rel_for_asset(role: str, family: str, filename: str) -> str:
    fn = os.path.basename((filename or "").strip())
    fam = (family or "").strip().lower()
    r = (role or "").strip().lower()
    if r == "lora":
        mapping = {
            "z_image": f"zit_loras/{fn}",
            "krea2": f"krea2_loras/{fn}",
            "qwen_image_2.1": f"qwen21_loras/{fn}",
            "moss_image": f"moss_loras/{fn}",
            "flux2_klein": f"f2k_loras/{fn}",
        }
        if fam in mapping:
            return mapping[fam]
        return f"{fam}_loras/{fn}" if (fam and fam != "unknown") else f"loras/{fn}"
    if r in ("diffusion_model", "checkpoint"):
        mapping = {
            "z_image": f"zit_models/{fn}",
            "krea2": f"krea2_models/{fn}",
            "qwen_image_2.1": f"qwen21_models/{fn}",
            "moss_image": f"moss_models/{fn}",
            "flux2_klein": f"f2k_models/{fn}",
        }
        if fam in mapping:
            return mapping[fam]
        return f"{fam}_models/{fn}" if (fam and fam != "unknown") else f"models/{fn}"
    if r == "model_other":
        return f"zit_models/{fn}" if fam == "z_image" else f"models/{fn}"
    if r in ("text_encoder", "llm_vlm"):
        mapping = {
            "z_image": f"zit_text_encoders/{fn}",
            "moss_image": f"moss_text_encoders/{fn}",
            "flux2_klein": f"f2k_text_encoders/{fn}",
            "krea2": f"krea2_text_encoders/{fn}",
        }
        return mapping.get(fam, f"text_encoders/{fn}")
    if r == "vae":
        return f"vae/{fn}"
    if r in ("upscaler", "upscaler_diffusion"):
        return f"upscale_models/{fn}"
    if r == "latent_upscaler":
        return f"latent_upscale_models/{fn}"
    return f"{fam}/{fn}" if (fam and fam != "unknown") else fn


def _resolve_quark_mount_path(entry: str) -> Optional[str]:
    s = (entry or "").strip()
    if not s:
        return None
    if s.startswith("quark_ai_pool/"):
        rel = s[len("quark_ai_pool/") :]
        return os.path.join("/mnt/quark/quark/AI生图资产库", rel)
    if s.startswith("/mnt/"):
        return s
    return os.path.join("/mnt/quark/quark", s)


# ---------------------------------------------------------------------------
# Pure Config-Driven ComfyUI Graph Compiler
# ---------------------------------------------------------------------------


def _input_defaults(recipe: Dict[str, Any]) -> Dict[str, Any]:
    vals: Dict[str, Any] = {}
    for k, v in (recipe.get("defaults") or {}).items():
        vals[k] = v
    for inp in recipe.get("inputs") or []:
        key = inp.get("key")
        if key and "default" in inp and inp["default"] is not None:
            vals[key] = copy.deepcopy(inp["default"])
    return vals


def _snap_dim(v: Any, default: int = 1024) -> int:
    try:
        n = int(round(float(v)))
    except Exception:
        n = default
    n = max(512, min(2048, n))
    return max(512, ((n + 16) // 32) * 32)


def _resolve_dimensions(recipe: Dict[str, Any], params: Dict[str, Any]) -> Tuple[int, int]:
    ratio = str(params.get("ratio") or "").strip()
    if ratio.lower() == "custom" and (params.get("custom_width") or params.get("custom_height")):
        return _snap_dim(params.get("custom_width"), 1024), _snap_dim(params.get("custom_height"), 1024)
    if params.get("width") and params.get("height"):
        return int(params["width"]), int(params["height"])
    for inp in recipe.get("inputs") or []:
        if inp.get("key") in ("ratio", "size"):
            opts = inp.get("options") or []
            for opt in opts:
                if str(opt.get("value", "")) == ratio and opt.get("width") and opt.get("height"):
                    return int(opt["width"]), int(opt["height"])
            # Fallback to default ratio option if ratio wasn't found
            if not ratio and opts:
                for opt in opts:
                    if opt.get("width") and opt.get("height"):
                        return int(opt["width"]), int(opt["height"])
    return 896, 1152


def _subst_placeholders(obj: Any, vars_map: Dict[str, Any]) -> Any:
    if isinstance(obj, dict):
        return {k: _subst_placeholders(v, vars_map) for k, v in obj.items()}
    if isinstance(obj, list):
        return [_subst_placeholders(v, vars_map) for v in obj]
    if isinstance(obj, str):
        exact = re.fullmatch(r"\{\{([a-zA-Z0-9_]+)\}\}", obj)
        if exact:
            key = exact.group(1)
            if key in vars_map:
                return vars_map[key]
            return obj
        if "{{" in obj:
            def _rep(m: re.Match) -> str:
                k = m.group(1)
                return str(vars_map.get(k, m.group(0)))

            return re.sub(r"\{\{([a-zA-Z0-9_]+)\}\}", _rep, obj)
    return obj


def _rewire_node_ref(
    graph: Dict[str, Any],
    old_ref: Any,
    new_ref: Any,
    skip_nodes: set,
    only_nodes: Optional[set] = None,
) -> None:
    if old_ref == new_ref:
        return
    for nid, node in graph.items():
        if nid in skip_nodes or not isinstance(node, dict):
            continue
        if only_nodes is not None and str(nid) not in only_nodes:
            continue
        inputs = node.get("inputs")
        if not isinstance(inputs, dict):
            continue
        for k, v in list(inputs.items()):
            if v == old_ref:
                inputs[k] = list(new_ref) if isinstance(new_ref, (list, tuple)) else new_ref


def _eval_conditional_branch(cond: Dict[str, Any], merged: Dict[str, Any]) -> Dict[str, Any]:
    pname = cond.get("param")
    raw_val = merged.get(pname)
    cases = cond.get("cases")
    if isinstance(cases, dict):
        key = str(raw_val if raw_val is not None else "")
        return cases.get(key) or cond.get("default") or {}
    when = str(cond.get("when") or "truthy").strip().lower()
    if when == "non_empty":
        if isinstance(raw_val, (list, dict, tuple, set)):
            flag = len(raw_val) > 0
        elif raw_val is None:
            flag = False
        else:
            flag = bool(str(raw_val).strip())
    elif when == "len_gte":
        try:
            need_n = int(cond.get("value", 2))
        except Exception:
            need_n = 2
        flag = isinstance(raw_val, (list, dict, tuple, set)) and len(raw_val) >= need_n
    elif when == "equals":
        flag = str(raw_val if raw_val is not None else "") == str(cond.get("value", ""))
    elif when == "not_equals":
        flag = str(raw_val if raw_val is not None else "") != str(cond.get("value", ""))
    else:
        flag = bool(raw_val)
    return (cond.get("if_true") if flag else cond.get("if_false")) or {}


def _apply_lora_chain_macro(graph: Dict[str, Any], merged: Dict[str, Any], lora_macro: Dict[str, Any]) -> None:
    if not isinstance(lora_macro, dict):
        return
    param_key = str(lora_macro.get("param", "loras"))
    loras_raw = merged.get(param_key) or []
    follow = lora_macro.get("follow_node_input")
    if isinstance(follow, dict):
        fnid = str(follow.get("node", ""))
        fkey = str(follow.get("input", "model"))
        fnode = graph.get(fnid)
        if not isinstance(fnode, dict):
            return
        cur_val = (fnode.get("inputs") or {}).get(fkey)
        if not isinstance(cur_val, list):
            return
        base_ref = list(cur_val)
    else:
        base_ref = list(lora_macro.get("base_ref") or ["1", 0])
    mode = str(lora_macro.get("mode") or "model_only").strip().lower()
    clip_ref = list(lora_macro.get("clip_ref") or ["2", 0]) if mode == "model_and_clip" else []
    target_nodes = lora_macro.get("target_nodes")
    only_nodes = {str(x) for x in target_nodes} if isinstance(target_nodes, list) and target_nodes else None

    nid_cursor = int(lora_macro.get("node_id_start", 100))
    cur_model = list(base_ref)
    cur_clip = list(clip_ref)
    created_lora_ids = set()
    for item in loras_raw:
        if not isinstance(item, dict):
            continue
        lname = str(item.get("name") or "").strip()
        if not lname:
            continue
        strength = float(item.get("strength", 1.0))
        strength_clip = float(item.get("strength_clip", strength))
        lid = str(nid_cursor)
        while lid in graph:
            nid_cursor += 1
            lid = str(nid_cursor)
        nid_cursor += 1
        created_lora_ids.add(lid)
        if mode == "model_and_clip":
            graph[lid] = {
                "class_type": "LoraLoader",
                "inputs": {
                    "model": list(cur_model),
                    "clip": list(cur_clip),
                    "lora_name": lname,
                    "strength_model": strength,
                    "strength_clip": strength_clip,
                },
            }
            cur_model = [lid, 0]
            cur_clip = [lid, 1]
        else:
            graph[lid] = {
                "class_type": "LoraLoaderModelOnly",
                "inputs": {
                    "model": list(cur_model),
                    "lora_name": lname,
                    "strength_model": strength,
                },
            }
            cur_model = [lid, 0]
    if cur_model != base_ref:
        _rewire_node_ref(graph, base_ref, cur_model, created_lora_ids, only_nodes=only_nodes)
    if mode == "model_and_clip" and cur_clip != clip_ref:
        _rewire_node_ref(graph, clip_ref, cur_clip, created_lora_ids, only_nodes=only_nodes)


def _snap_minimax_video_frames(duration_sec: Any) -> int:
    try:
        dur = max(1.0, min(20.0, float(duration_sec)))
    except Exception:
        dur = 5.0
    raw = max(5, int(round(dur * 24.0)))
    snapped = raw + (5 - (raw % 17)) % 17
    return min(481, max(5, snapped))


def _snap_viggle_frames(frames: Any) -> int:
    try:
        n = int(round(float(frames or 124)))
    except Exception:
        n = 124
    n = max(90, min(345, n))
    return max(90, min(345, 5 + int(round((n - 5) / 17.0)) * 17))


def _build_scail2_graph(
    recipe: Dict[str, Any],
    merged: Dict[str, Any],
    vars_map: Dict[str, Any],
    seed: int,
    prefix: str,
    remote_single_images: Optional[Dict[str, str]] = None,
    media_meta: Optional[Dict[str, Dict[str, Any]]] = None,
) -> Dict[str, Any]:
    r_single = remote_single_images or {}
    defaults = dict(recipe.get("defaults") or {})
    src_img = str(r_single.get("source_image") or merged.get("source_image") or "ref.png").strip()
    drv_vid = str(r_single.get("driving_video") or merged.get("driving_video") or "driving.mp4").strip()
    width = int(vars_map.get("width") or 512)
    height = int(vars_map.get("height") or 896)

    scail_mode = str(merged.get("scail_mode") or "animate").strip().lower()
    replacement_mode = scail_mode == "replace"
    use_dpo = bool(merged.get("use_dpo", True))
    use_turbo = bool(merged.get("use_turbo", True))
    use_relayvsr = bool(merged.get("use_relayvsr", True))
    try:
        steps = max(1, int(round(float(merged.get("steps") or 6))))
    except Exception:
        steps = 6
    try:
        cfg = float(merged.get("cfg") if merged.get("cfg") is not None else 1.0)
    except Exception:
        cfg = 1.0
    try:
        shift = float(merged.get("shift") if merged.get("shift") is not None else 5.0)
    except Exception:
        shift = 5.0

    prompt_txt = str(merged.get("prompt") or "")
    neg_txt = str(merged.get("negative_prompt") or "")
    drv_subj = str(merged.get("driving_subject") or "person").strip() or "person"
    ref_subj = str(merged.get("ref_subject") or "person").strip() or "person"

    try:
        start_sec = max(0.0, float(merged.get("start_sec") or 0.0))
    except Exception:
        start_sec = 0.0
    try:
        req_dur = max(1.0, min(20.0, float(merged.get("max_seconds") or 5.0)))
    except Exception:
        req_dur = 5.0

    drv_meta = (media_meta or {}).get("driving_video") or {}
    vid_fps = float(drv_meta.get("fps") or 30.0)
    if vid_fps <= 1.0 or vid_fps > 120.0:
        vid_fps = 30.0
    vid_dur = float(drv_meta.get("duration_sec") or 0.0)
    eff_dur = min(req_dur, max(1.0, vid_dur - start_sec)) if vid_dur > start_sec + 0.5 else req_dur
    eff_frames = max(17, int(round(eff_dur * vid_fps)))
    vid_total_frames = int(drv_meta.get("frame_count") or 0)
    if vid_total_frames > 0:
        avail_frames = max(17, vid_total_frames - int(round(start_sec * vid_fps)))
        eff_frames = min(eff_frames, avail_frames)
    num_segments = max(1, min(6, math.ceil(max(1, eff_frames - 5) / 76.0)))

    diffusion_model = str(merged.get("diffusion_model") or defaults.get("diffusion_model") or "wan2.1_14B_SCAIL_2_int8_convrot.safetensors").strip()
    text_encoder = str(merged.get("text_encoder") or defaults.get("text_encoder") or "umt5_xxl_fp8_e4m3fn_scaled.safetensors").strip()
    vae_name = str(merged.get("vae") or defaults.get("vae") or "wan_2.1_vae.safetensors").strip()
    clip_vision = str(merged.get("clip_vision") or defaults.get("clip_vision") or "clip_vision_h.safetensors").strip()
    sam_model = str(merged.get("sam_model") or defaults.get("sam_model") or "sam3.1_multiplex_fp16.safetensors").strip()
    dpo_lora = str(merged.get("dpo_lora") or defaults.get("dpo_lora") or "wan2.1_SCAIL_2_DPO_lora_bf16.safetensors").strip()
    relight_lora = str(merged.get("relight_lora") or defaults.get("relight_lora") or "wan2.1_SCAIL_2_relight_lora_bf16.safetensors").strip()
    turbo_lora = str(merged.get("turbo_lora") or defaults.get("turbo_lora") or "lightx2v_I2V_14B_480p_cfg_step_distill_rank64_bf16.safetensors").strip()
    relay_model = str(merged.get("relayvsr_model") or defaults.get("relayvsr_model") or "relayvsr_x2_lightx2v_int8_convrot.safetensors").strip()
    relay_vae = str(merged.get("relayvsr_vae") or defaults.get("relayvsr_vae") or "relayvsr_flash_vae_x2_fp32.safetensors").strip()

    graph: Dict[str, Any] = {
        "1": {"class_type": "UNETLoader", "inputs": {"unet_name": diffusion_model, "weight_dtype": "default"}},
    }
    cur_model: Any = ["1", 0]
    lora_nid = 100
    builtin_loras: List[Tuple[str, float]] = []
    if use_dpo and dpo_lora:
        builtin_loras.append((dpo_lora, 1.0))
    if replacement_mode and relight_lora:
        builtin_loras.append((relight_lora, 1.0))
    if use_turbo and turbo_lora:
        builtin_loras.append((turbo_lora, 0.8))
    for item in merged.get("loras") or []:
        if isinstance(item, dict) and str(item.get("name") or "").strip():
            builtin_loras.append((str(item["name"]).strip(), float(item.get("strength", 1.0))))
    for lname, lstr in builtin_loras:
        nid = str(lora_nid)
        lora_nid += 1
        graph[nid] = {
            "class_type": "LoraLoaderModelOnly",
            "inputs": {"model": list(cur_model), "lora_name": lname, "strength_model": lstr},
        }
        cur_model = [nid, 0]

    graph["5"] = {"class_type": "ModelSamplingSD3", "inputs": {"model": list(cur_model), "shift": shift}}
    graph["6"] = {"class_type": "BasicScheduler", "inputs": {"model": ["5", 0], "scheduler": "simple", "steps": steps, "denoise": 1.0}}
    graph["7"] = {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}}
    graph["8"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": text_encoder, "type": "wan", "device": "default"}}
    graph["9"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["8", 0], "text": prompt_txt}}
    graph["10"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["8", 0], "text": neg_txt}}
    graph["11"] = {"class_type": "VAELoader", "inputs": {"vae_name": vae_name}}
    graph["12"] = {"class_type": "CLIPVisionLoader", "inputs": {"clip_name": clip_vision}}
    graph["13"] = {"class_type": "LoadImage", "inputs": {"image": src_img}}
    graph["14"] = {"class_type": "CLIPVisionEncode", "inputs": {"clip_vision": ["12", 0], "image": ["13", 0], "crop": "none"}}
    graph["15"] = {"class_type": "CheckpointLoaderSimple", "inputs": {"ckpt_name": sam_model}}
    graph["16"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["15", 1], "text": ref_subj}}
    graph["17"] = {
        "class_type": "SAM3_VideoTrack",
        "inputs": {"images": ["13", 0], "model": ["15", 0], "conditioning": ["16", 0], "detection_threshold": 0.5, "max_objects": 4, "detect_interval": 1},
    }
    graph["18"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["15", 1], "text": drv_subj}}
    graph["19"] = {"class_type": "LoadVideo", "inputs": {"file": drv_vid}}
    graph["20"] = {"class_type": "Video Slice", "inputs": {"video": ["19", 0], "start_time": start_sec, "duration": eff_dur, "strict_duration": False}}
    graph["21"] = {"class_type": "GetVideoComponents", "inputs": {"video": ["20", 0]}}

    seg_refs: List[List[Any]] = []
    prev_decoded_ref: Optional[List[Any]] = None
    prev_scail_id: Optional[str] = None
    for seg_idx in range(num_segments):
        base = 300 + seg_idx * 20
        n_slice = str(base)
        n_resize = str(base + 1)
        n_size = str(base + 2)
        n_drv_track = str(base + 3)
        n_mask = str(base + 4)
        n_scail = str(base + 5)
        n_sampler = str(base + 6)
        n_decode = str(base + 7)

        graph[n_slice] = {"class_type": "ImageFromBatch", "inputs": {"image": ["21", 0], "batch_index": seg_idx * 76, "length": 81}}
        graph[n_resize] = {
            "class_type": "ResizeImageMaskNode",
            "inputs": {
                "input": [n_slice, 0],
                "resize_type": "scale dimensions",
                "resize_type.width": width,
                "resize_type.height": height,
                "resize_type.crop": "center",
                "scale_method": "area",
            },
        }
        graph[n_size] = {"class_type": "GetImageSize", "inputs": {"image": [n_resize, 0]}}
        graph[n_drv_track] = {
            "class_type": "SAM3_VideoTrack",
            "inputs": {"images": [n_resize, 0], "model": ["15", 0], "conditioning": ["18", 0], "detection_threshold": 0.5, "max_objects": 4, "detect_interval": 1},
        }
        graph[n_mask] = {
            "class_type": "SCAIL2ColoredMask",
            "inputs": {
                "driving_track_data": [n_drv_track, 0],
                "ref_track_data": ["17", 0],
                "object_indices": "",
                "sort_by": "left_to_right",
                "replacement_mode": replacement_mode,
            },
        }
        scail_inputs: Dict[str, Any] = {
            "positive": ["9", 0],
            "negative": ["10", 0],
            "vae": ["11", 0],
            "pose_video": [n_resize, 0],
            "pose_video_mask": [n_mask, 0],
            "reference_image": ["13", 0],
            "reference_image_mask": [n_mask, 1],
            "clip_vision_output": ["14", 0],
            "width": [n_size, 0],
            "height": [n_size, 1],
            "length": [n_size, 2],
            "batch_size": 1,
            "pose_strength": 1.0,
            "pose_start": 0.0,
            "pose_end": 1.0,
            "previous_frame_count": 5,
            "replacement_mode": replacement_mode,
            "video_frame_offset": [prev_scail_id, 3] if (seg_idx > 0 and prev_scail_id) else 0,
        }
        if seg_idx > 0 and prev_decoded_ref is not None:
            scail_inputs["previous_frames"] = list(prev_decoded_ref)
        graph[n_scail] = {"class_type": "WanSCAILToVideo", "inputs": scail_inputs}
        graph[n_sampler] = {
            "class_type": "SamplerCustom",
            "inputs": {
                "model": ["5", 0],
                "positive": [n_scail, 0],
                "negative": [n_scail, 1],
                "sampler": ["7", 0],
                "sigmas": ["6", 0],
                "latent_image": [n_scail, 2],
                "add_noise": True,
                "noise_seed": int(seed) + seg_idx,
                "cfg": cfg,
            },
        }
        graph[n_decode] = {"class_type": "VAEDecode", "inputs": {"samples": [n_sampler, 1], "vae": ["11", 0]}}

        if seg_idx == 0:
            seg_refs.append([n_decode, 0])
        else:
            n_trim = str(base + 8)
            n_ref1 = str(base + 9)
            n_cmatch = str(base + 10)
            graph[n_trim] = {"class_type": "ImageFromBatch", "inputs": {"image": [n_decode, 0], "batch_index": 5, "length": 4096}}
            graph[n_ref1] = {"class_type": "ImageFromBatch", "inputs": {"image": list(prev_decoded_ref or [n_decode, 0]), "batch_index": -1, "length": 1}}
            graph[n_cmatch] = {
                "class_type": "ColorTransfer",
                "inputs": {
                    "image_target": [n_trim, 0],
                    "image_ref": [n_ref1, 0],
                    "method": "reinhard_lab",
                    "source_stats": "per_frame",
                    "strength": 1.0,
                },
            }
            seg_refs.append([n_cmatch, 0])

        prev_decoded_ref = [n_decode, 0]
        prev_scail_id = n_scail

    if len(seg_refs) == 1:
        frames_ref = seg_refs[0]
    else:
        batch_inputs = {f"images.image{idx}": list(ref) for idx, ref in enumerate(seg_refs)}
        graph["450"] = {"class_type": "BatchImagesNode", "inputs": batch_inputs}
        frames_ref = ["450", 0]

    if use_relayvsr:
        graph["460"] = {"class_type": "UNETLoader", "inputs": {"unet_name": relay_model, "weight_dtype": "default"}}
        graph["461"] = {"class_type": "VAELoader", "inputs": {"vae_name": relay_vae}}
        graph["462"] = {"class_type": "RelayVSRConditioning", "inputs": {"model": ["460", 0], "images": list(frames_ref)}}
        graph["463"] = {
            "class_type": "KSampler",
            "inputs": {
                "model": ["460", 0],
                "seed": int(seed),
                "steps": 1,
                "cfg": 1.0,
                "sampler_name": "euler",
                "scheduler": "simple",
                "positive": ["462", 0],
                "negative": ["462", 0],
                "latent_image": ["462", 1],
                "denoise": 1.0,
            },
        }
        graph["464"] = {"class_type": "VSRDecode", "inputs": {"vae": ["461", 0], "samples": ["463", 0], "images": list(frames_ref), "detail": 1.0}}
        frames_ref = ["464", 0]

    graph["470"] = {"class_type": "CreateVideo", "inputs": {"images": list(frames_ref), "audio": ["21", 1], "fps": ["21", 2]}}
    graph["471"] = {"class_type": "SaveVideo", "inputs": {"video": ["470", 0], "filename_prefix": prefix, "format": "mp4", "format.codec": "h264"}}
    return graph


def _plan_axis_tiles(length: int, tile_size: int, overlap: int = 256) -> List[Tuple[int, int]]:
    t_sz = max(512, min(int(tile_size), int(length)))
    t_sz = max(512, (t_sz // 32) * 32)
    if length <= t_sz:
        return [(0, length)]
    step = max(256, t_sz - overlap)
    count = max(2, min(4, math.ceil((length - overlap) / float(step))))
    intervals: List[Tuple[int, int]] = []
    for i in range(count):
        if i == count - 1:
            start = length - t_sz
        else:
            raw_s = int(round(i * (length - t_sz) / float(count - 1)))
            start = max(0, min(length - t_sz, (raw_s // 32) * 32))
        intervals.append((start, start + t_sz))
    return intervals


def _plan_h3_tiles(width: int, height: int, tile_size: int = 2048, overlap: int = 256) -> Tuple[List[Tuple[int, int]], List[Tuple[int, int]]]:
    return _plan_axis_tiles(width, tile_size, overlap), _plan_axis_tiles(height, tile_size, overlap)


def _build_minimax_h3_upscale_graph(
    recipe: Dict[str, Any],
    merged: Dict[str, Any],
    seed: int,
    prefix: str,
    remote_single_images: Optional[Dict[str, str]] = None,
    media_meta: Optional[Dict[str, Dict[str, Any]]] = None,
) -> Dict[str, Any]:
    r_single = remote_single_images or {}
    defaults = dict(recipe.get("defaults") or {})
    src_img = str(r_single.get("source_image") or merged.get("source_image") or "source.png").strip()
    src_meta = (media_meta or {}).get("source_image") or {}
    src_w = max(64, int(src_meta.get("width") or 1024))
    src_h = max(64, int(src_meta.get("height") or 1024))

    try:
        long_edge = max(2048, min(8192, int(round(float(merged.get("output_long_edge") or 4096)))))
    except Exception:
        long_edge = 4096
    try:
        tile_sz = max(1536, min(2560, int(round(float(merged.get("tile_size") or 2048)))))
    except Exception:
        tile_sz = 2048
    try:
        steps = max(2, min(30, int(round(float(merged.get("steps") or 6)))))
    except Exception:
        steps = 6
    sampler_name = str(merged.get("sampler_name") or "lcm").strip() or "lcm"
    prompt_txt = str(merged.get("prompt") or "保持构图与颜色不变，将图像高清还原为惊人的8K画质。")
    raw_cm = str(merged.get("color_match") or "wavelet").strip().lower()
    cm_map = {"wavelet": "wavelet", "lab": "reinhard_lab", "reinhard_lab": "reinhard_lab", "mkl": "mkl_lab", "mkl_lab": "mkl_lab"}
    color_method = cm_map.get(raw_cm, "")

    scale = long_edge / float(max(src_w, src_h))
    out_w = max(512, min(8192, int(round((src_w * scale) / 32.0)) * 32))
    out_h = max(512, min(8192, int(round((src_h * scale) / 32.0)) * 32))
    xs, ys = _plan_h3_tiles(out_w, out_h, tile_size=tile_sz, overlap=256)

    diffusion_model = str(merged.get("diffusion_model") or defaults.get("diffusion_model") or "minimax_h3_image_pruned_int8_convrot.safetensors").strip()
    text_encoder = str(merged.get("text_encoder") or defaults.get("text_encoder") or "qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors").strip()
    vae_name = str(merged.get("vae") or defaults.get("vae") or "minimax_h3_image_vae_fp16.safetensors").strip()
    upscale_lora = str(merged.get("upscale_lora") or defaults.get("upscale_lora") or "minimax-H3-image-高清放大_GH.safetensors").strip()

    graph: Dict[str, Any] = {
        "1": {"class_type": "UNETLoader", "inputs": {"unet_name": diffusion_model, "weight_dtype": "default"}},
    }
    cur_model: Any = ["1", 0]
    lora_nid = 100
    all_loras: List[Tuple[str, float]] = []
    if upscale_lora:
        all_loras.append((upscale_lora, 1.0))
    for item in merged.get("loras") or []:
        if isinstance(item, dict) and str(item.get("name") or "").strip():
            all_loras.append((str(item["name"]).strip(), float(item.get("strength", 1.0))))
    for lname, lstr in all_loras:
        nid = str(lora_nid)
        lora_nid += 1
        graph[nid] = {
            "class_type": "LoraLoaderModelOnly",
            "inputs": {"model": list(cur_model), "lora_name": lname, "strength_model": lstr},
        }
        cur_model = [nid, 0]

    graph["2"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": text_encoder, "type": "minimax", "device": "default"}}
    graph["3"] = {"class_type": "VAELoader", "inputs": {"vae_name": vae_name}}
    graph["4"] = {"class_type": "LoadImage", "inputs": {"image": src_img}}
    graph["5"] = {
        "class_type": "ResizeImageMaskNode",
        "inputs": {
            "input": ["4", 0],
            "resize_type": "scale dimensions",
            "resize_type.width": out_w,
            "resize_type.height": out_h,
            "resize_type.crop": "disabled",
            "scale_method": "bicubic",
        },
    }
    graph["6"] = {"class_type": "KSamplerSelect", "inputs": {"sampler_name": sampler_name}}
    graph["7"] = {"class_type": "BasicScheduler", "inputs": {"model": list(cur_model), "scheduler": "simple", "steps": steps, "denoise": 1.0}}

    canvas_ref: List[Any] = ["5", 0]
    is_single = len(xs) == 1 and len(ys) == 1
    tile_idx = 0
    for iy, (y0, y1) in enumerate(ys):
        for ix, (x0, x1) in enumerate(xs):
            tw = x1 - x0
            th = y1 - y0
            base = 300 + tile_idx * 20
            if is_single:
                crop_ref = ["5", 0]
            else:
                n_crop = str(base)
                graph[n_crop] = {"class_type": "ImageCrop", "inputs": {"image": ["5", 0], "width": tw, "height": th, "x": x0, "y": y0}}
                crop_ref = [n_crop, 0]

            n_cond = str(base + 1)
            n_guider = str(base + 2)
            n_noise = str(base + 3)
            n_samp = str(base + 4)
            n_dec = str(base + 5)
            graph[n_cond] = {
                "class_type": "MiniMaxH3ImageConditioning",
                "inputs": {"clip": ["2", 0], "vae": ["3", 0], "prompt": prompt_txt, "width": tw, "height": th, "images.image_0": crop_ref},
            }
            graph[n_guider] = {"class_type": "BasicGuider", "inputs": {"model": list(cur_model), "conditioning": [n_cond, 0]}}
            graph[n_noise] = {"class_type": "RandomNoise", "inputs": {"noise_seed": int(seed) + tile_idx}}
            graph[n_samp] = {
                "class_type": "SamplerCustomAdvanced",
                "inputs": {"noise": [n_noise, 0], "guider": [n_guider, 0], "sampler": ["6", 0], "sigmas": ["7", 0], "latent_image": [n_cond, 1]},
            }
            graph[n_dec] = {"class_type": "VAEDecode", "inputs": {"samples": [n_samp, 0], "vae": ["3", 0]}}
            tile_ref: List[Any] = [n_dec, 0]

            if color_method:
                n_cm = str(base + 6)
                graph[n_cm] = {
                    "class_type": "ColorTransfer",
                    "inputs": {
                        "image_target": tile_ref,
                        "image_ref": crop_ref,
                        "method": color_method,
                        "source_stats": "per_frame",
                        "strength": 1.0,
                    },
                }
                tile_ref = [n_cm, 0]

            if is_single:
                canvas_ref = tile_ref
            else:
                n_solid = str(base + 7)
                n_feather = str(base + 8)
                n_comp = str(base + 9)
                graph[n_solid] = {"class_type": "SolidMask", "inputs": {"value": 1.0, "width": tw, "height": th}}
                mask_ref: List[Any] = [n_solid, 0]
                f_left = min(96, tw // 4) if ix > 0 else 0
                f_top = min(96, th // 4) if iy > 0 else 0
                if f_left > 0 or f_top > 0:
                    graph[n_feather] = {
                        "class_type": "FeatherMask",
                        "inputs": {"mask": [n_solid, 0], "left": f_left, "top": f_top, "right": 0, "bottom": 0},
                    }
                    mask_ref = [n_feather, 0]
                graph[n_comp] = {
                    "class_type": "ImageCompositeMasked",
                    "inputs": {"destination": list(canvas_ref), "source": tile_ref, "x": x0, "y": y0, "resize_source": False, "mask": mask_ref},
                }
                canvas_ref = [n_comp, 0]
            tile_idx += 1

    graph["490"] = {"class_type": "SaveImage", "inputs": {"images": list(canvas_ref), "filename_prefix": prefix}}
    return graph


def _apply_minimax_h3_two_pass(
    graph: Dict[str, Any],
    recipe: Dict[str, Any],
    merged: Dict[str, Any],
    vars_map: Dict[str, Any],
    seed: int,
) -> None:
    if recipe.get("id") not in ("colab_minimax_h3_video", "colab_minimax_h3_r2v"):
        return
    if not bool(merged.get("two_pass_upscale", False)):
        return
    if "10" not in graph or "6" not in graph or "8" not in graph:
        return

    defaults = dict(recipe.get("defaults") or {})
    up_model = str(merged.get("latent_upscaler") or defaults.get("latent_upscaler") or "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors").strip()
    if not up_model:
        return
    try:
        scale = max(1.1, min(2.5, float(merged.get("upscale_scale") or 1.5)))
    except Exception:
        scale = 1.5
    try:
        pass2_steps = max(2, min(20, int(round(float(merged.get("pass2_steps") or 4)))))
    except Exception:
        pass2_steps = 4
    try:
        pass2_denoise = max(0.1, min(1.0, float(merged.get("pass2_denoise") if merged.get("pass2_denoise") is not None else 0.5)))
    except Exception:
        pass2_denoise = 0.5

    w = int(vars_map.get("width") or 1344)
    h = int(vars_map.get("height") or 768)
    up_w = max(512, min(2560, int(round((w * scale) / 32.0)) * 32))
    up_h = max(512, min(2560, int(round((h * scale) / 32.0)) * 32))

    model_ref = list((graph.get("6") or {}).get("inputs", {}).get("model") or ["1", 0])
    graph["30"] = {"class_type": "LatentUpscaleModelLoader", "inputs": {"model_name": up_model}}
    graph["31"] = {
        "class_type": "MiniMaxH3LatentUpscaleWithModel",
        "inputs": {"model": ["30", 0], "samples": ["10", 0], "width": up_w, "height": up_h},
    }
    graph["32"] = {"class_type": "RandomNoise", "inputs": {"noise_seed": int(seed) + 1}}
    graph["33"] = {
        "class_type": "BasicScheduler",
        "inputs": {"model": list(model_ref), "scheduler": "simple", "steps": pass2_steps, "denoise": pass2_denoise},
    }
    graph["34"] = {
        "class_type": "SamplerCustomAdvanced",
        "inputs": {
            "noise": ["32", 0],
            "guider": ["6", 0],
            "sampler": ["8", 0],
            "sigmas": ["33", 0],
            "latent_image": ["31", 0],
        },
    }
    if "11" in graph:
        graph["11"].setdefault("inputs", {})["samples"] = ["34", 0]
    if "12" in graph:
        graph["12"].setdefault("inputs", {})["samples"] = ["34", 0]


def _build_viggle_remake_graph(
    recipe: Dict[str, Any],
    merged: Dict[str, Any],
    seed: int,
    prefix: str,
    remote_images: Optional[List[str]] = None,
    remote_single_images: Optional[Dict[str, str]] = None,
    media_meta: Optional[Dict[str, Dict[str, Any]]] = None,
) -> Dict[str, Any]:
    r_single = remote_single_images or {}
    defaults = dict(recipe.get("defaults") or {})
    mode = str(merged.get("mode") or "swap").strip().lower()
    if mode not in ("swap", "edit"):
        mode = "swap"

    dm = str(merged.get("diffusion_model") or defaults.get(f"comfy_{mode}_model") or "").strip()
    if not dm or "-int4" in dm.lower() or "-nvfp4" in dm.lower():
        dm = str(defaults.get(f"comfy_{mode}_model") or f"viggle_remake_{mode}_pruned_int8_convrot.safetensors")
    elif "viggle" in dm.lower() and mode == "edit" and "swap" in dm.lower():
        dm = dm.replace("swap", "edit")
    elif "viggle" in dm.lower() and mode == "swap" and "edit" in dm.lower():
        dm = dm.replace("edit", "swap")

    te = str(merged.get("text_encoder") or defaults.get("text_encoder") or "qwen3vl_32b_minimax_h3_int8_convrot.safetensors").strip()
    vae_vid = str(merged.get("vae") or defaults.get("vae") or "minimax_h3_video_vae_int8_convrot.safetensors").strip()
    vae_aud = str(merged.get("audio_vae") or defaults.get("audio_vae") or "minimax_h3_audio_vae_fp32.safetensors").strip()
    src_vid = str(r_single.get("source_video") or merged.get("source_video") or "source.mp4").strip()
    ref_imgs = list(remote_images or merged.get("images") or [])[:4]
    if not ref_imgs:
        ref_imgs = ["ref1.png"]

    frames = _snap_viggle_frames(merged.get("frames") or 124)
    try:
        short_edge = 736 if int(round(float(merged.get("short_edge") or 480))) >= 736 else 480
    except Exception:
        short_edge = 480
    try:
        keyframe_until = max(0.0, min(1.0, float(merged.get("keyframe_until") if merged.get("keyframe_until") is not None else 0.9)))
    except Exception:
        keyframe_until = 0.9
    pins = str(merged.get("pins") or "").strip()
    sigmas = (
        "1.0, 0.983607, 0.96, 0.923077, 0.857143, 0.705882, 0.0"
        if mode == "edit"
        else "1.0, 0.990476, 0.965243, 0.923077, 0.8, 0.631579, 0.0"
    )

    graph: Dict[str, Any] = {
        "1": {"class_type": "UNETLoader", "inputs": {"unet_name": dm, "weight_dtype": "default"}},
    }
    if "viggle" in dm.lower():
        model_for_kf: Any = ["1", 0]
    else:
        lora_name = str(defaults.get(f"{mode}_lora") or f"viggle_remake_{mode}_comfyui.safetensors").strip()
        graph["2"] = {
            "class_type": "LoraLoaderBypassModelOnly",
            "inputs": {"model": ["1", 0], "lora_name": lora_name, "strength_model": 1.0},
        }
        model_for_kf = ["2", 0]

    graph["3"] = {"class_type": "RemakeKeyframeUntil", "inputs": {"model": model_for_kf, "keyframe_until": keyframe_until}}
    graph["4"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": te, "type": "minimax", "device": "default"}}
    graph["5"] = {"class_type": "VAELoader", "inputs": {"vae_name": vae_vid}}
    graph["6"] = {"class_type": "VAELoader", "inputs": {"vae_name": vae_aud}}
    graph["7"] = {"class_type": "LoadVideo", "inputs": {"file": src_vid}}
    graph["8"] = {"class_type": "GetVideoComponents", "inputs": {"video": ["7", 0]}}

    cond_inputs: Dict[str, Any] = {
        "clip": ["4", 0],
        "vae": ["5", 0],
        "audio_vae": ["6", 0],
        "source": ["8", 0],
        "prompt": str(merged.get("prompt") or ""),
        "pins": pins,
        "frames": frames,
        "short_edge": short_edge,
    }
    has_src_audio = bool(((media_meta or {}).get("source_video") or {}).get("has_audio", True))
    if has_src_audio:
        cond_inputs["audio"] = ["8", 1]
    for idx, im in enumerate(ref_imgs, start=1):
        img_nid = str(20 + idx - 1)
        graph[img_nid] = {"class_type": "LoadImage", "inputs": {"image": im}}
        cond_inputs[f"ref_{idx}"] = [img_nid, 0]

    graph["11"] = {"class_type": "RemakeConditioning", "inputs": cond_inputs}
    graph["12"] = {"class_type": "RemakeNoise", "inputs": {"positive": ["11", 0], "seed": int(seed)}}
    graph["13"] = {"class_type": "BasicGuider", "inputs": {"model": ["3", 0], "conditioning": ["11", 0]}}
    graph["14"] = {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}}
    graph["15"] = {"class_type": "ManualSigmas", "inputs": {"sigmas": sigmas}}
    graph["16"] = {
        "class_type": "SamplerCustomAdvanced",
        "inputs": {
            "noise": ["12", 0],
            "guider": ["13", 0],
            "sampler": ["14", 0],
            "sigmas": ["15", 0],
            "latent_image": ["11", 1],
        },
    }
    graph["17"] = {"class_type": "VAEDecode", "inputs": {"samples": ["16", 0], "vae": ["5", 0]}}
    graph["18"] = {"class_type": "VAEDecodeAudio", "inputs": {"samples": ["16", 0], "vae": ["6", 0]}}
    graph["19"] = {"class_type": "CreateVideo", "inputs": {"images": ["17", 0], "audio": ["18", 0], "fps": 24.0}}
    graph["30"] = {
        "class_type": "SaveVideo",
        "inputs": {"video": ["19", 0], "filename_prefix": prefix, "format": "mp4", "format.codec": "h264"},
    }
    return graph


def _build_minimax_h3_dub_graph(
    recipe: Dict[str, Any],
    merged: Dict[str, Any],
    seed: int,
    prefix: str,
    remote_single_images: Optional[Dict[str, str]] = None,
    media_meta: Optional[Dict[str, Dict[str, Any]]] = None,
) -> Dict[str, Any]:
    r_single = remote_single_images or {}
    defaults = dict(recipe.get("defaults") or {})
    dm = str(merged.get("diffusion_model") or defaults.get("diffusion_model") or "minimax_h3_ref2va_pruned_int8_convrot.safetensors").strip()
    te = str(merged.get("text_encoder") or defaults.get("text_encoder") or "qwen3vl_32b_minimax_h3_int8_convrot.safetensors").strip()
    vae_vid = str(merged.get("vae") or defaults.get("vae") or "minimax_h3_video_vae_int8_convrot.safetensors").strip()
    vae_aud = str(merged.get("audio_vae") or defaults.get("audio_vae") or "minimax_h3_audio_vae_fp32.safetensors").strip()
    src_vid = str(r_single.get("source_video") or merged.get("source_video") or "source.mp4").strip()
    ref_aud = str(r_single.get("reference_audio") or "").strip()
    out_fmt = str(merged.get("output_format") or "mp4").strip().lower()
    try:
        steps = max(3, min(30, int(round(float(merged.get("steps") or 8)))))
    except Exception:
        steps = 8

    s_meta = (media_meta or {}).get("source_video") or {}
    src_w = int(s_meta.get("width") or 1280)
    src_h = int(s_meta.get("height") or 720)
    ratio = src_w / max(1, src_h)
    nom_w, nom_h = (768 * ratio, 768.0) if ratio >= 1.0 else (768.0, 768.0 / max(0.1, ratio))
    if nom_w * nom_h > 768 * 1344:
        sc = math.sqrt((768 * 1344) / (nom_w * nom_h))
        nom_w, nom_h = nom_w * sc, nom_h * sc
    cw = max(512, int(round(nom_w / 32.0)) * 32)
    ch = max(512, int(round(nom_h / 32.0)) * 32)
    src_dur = float(s_meta.get("duration_sec") or 5.0)
    vlen = _snap_minimax_video_frames(min(15.0, max(1.0, src_dur)))

    graph: Dict[str, Any] = {
        "1": {"class_type": "UNETLoader", "inputs": {"unet_name": dm, "weight_dtype": "default"}},
        "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": te, "type": "minimax", "device": "default"}},
        "3": {"class_type": "VAELoader", "inputs": {"vae_name": vae_vid}},
        "4": {"class_type": "VAELoader", "inputs": {"vae_name": vae_aud}},
        "20": {"class_type": "LoadVideo", "inputs": {"file": src_vid}},
        "21": {"class_type": "GetVideoComponents", "inputs": {"video": ["20", 0]}},
    }
    cur_model: Any = ["1", 0]
    nid_c = 100
    for item in merged.get("loras") or []:
        if not isinstance(item, dict) or not str(item.get("name") or "").strip():
            continue
        graph[str(nid_c)] = {
            "class_type": "LoraLoaderModelOnly",
            "inputs": {"model": list(cur_model), "lora_name": str(item["name"]).strip(), "strength_model": float(item.get("strength", 1.0))},
        }
        cur_model = [str(nid_c), 0]
        nid_c += 1

    r2v_inputs: Dict[str, Any] = {
        "clip": ["2", 0],
        "vae": ["3", 0],
        "audio_vae": ["4", 0],
        "prompt": str(merged.get("prompt") or ""),
        "width": cw,
        "height": ch,
        "length": vlen,
        "ref_image_size": "match",
        "ref_videos.ref_video_0": ["21", 0],
    }
    if ref_aud:
        graph["22"] = {"class_type": "LoadAudio", "inputs": {"audio": ref_aud}}
        r2v_inputs["ref_audios.ref_audio_0"] = ["22", 0]

    graph["5"] = {"class_type": "MiniMaxH3ReferenceToVideo", "inputs": r2v_inputs}
    graph["6"] = {"class_type": "BasicGuider", "inputs": {"model": list(cur_model), "conditioning": ["5", 0]}}
    graph["7"] = {"class_type": "RandomNoise", "inputs": {"noise_seed": int(seed)}}
    graph["8"] = {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "res_multistep"}}
    graph["9"] = {"class_type": "BasicScheduler", "inputs": {"model": list(cur_model), "scheduler": "simple", "steps": steps, "denoise": 1.0}}
    graph["10"] = {
        "class_type": "SamplerCustomAdvanced",
        "inputs": {"noise": ["7", 0], "guider": ["6", 0], "sampler": ["8", 0], "sigmas": ["9", 0], "latent_image": ["5", 1]},
    }
    graph["12"] = {"class_type": "VAEDecodeAudio", "inputs": {"samples": ["10", 0], "vae": ["4", 0]}}
    if out_fmt == "wav":
        graph["13"] = {"class_type": "SaveAudioAdvanced", "inputs": {"audio": ["12", 0], "filename_prefix": prefix, "format": "flac"}}
    else:
        graph["13"] = {"class_type": "CreateVideo", "inputs": {"images": ["21", 0], "audio": ["12", 0], "fps": ["21", 2]}}
        graph["14"] = {"class_type": "SaveVideo", "inputs": {"video": ["13", 0], "filename_prefix": prefix, "format": "mp4", "format.codec": "h264"}}
    return graph


def _apply_minimax_h3_extend_and_audio(
    graph: Dict[str, Any],
    recipe: Dict[str, Any],
    merged: Dict[str, Any],
    remote_single_images: Optional[Dict[str, str]] = None,
    media_meta: Optional[Dict[str, Dict[str, Any]]] = None,
) -> None:
    rid = str(recipe.get("id") or "")
    if rid not in ("colab_minimax_h3_video", "colab_minimax_h3_r2v"):
        return
    if "5" not in graph or "6" not in graph:
        return
    r_single = remote_single_images or {}
    cur_pos: Any = list((graph["6"].get("inputs") or {}).get("conditioning") or ["5", 0])

    ref_aud = str(r_single.get("reference_audio") or "").strip()
    amode = str(merged.get("audio_mode") or "generate").strip().lower()
    if ref_aud and amode in ("clone", "forced"):
        graph["40"] = {"class_type": "LoadAudio", "inputs": {"audio": ref_aud}}
        if rid == "colab_minimax_h3_r2v":
            graph["5"].setdefault("inputs", {})["ref_audios.ref_audio_0"] = ["40", 0]
        if amode == "forced":
            graph["41"] = {
                "class_type": "MiniMaxH3AddGuide",
                "inputs": {
                    "positive": list(cur_pos),
                    "audio_vae": ["4", 0],
                    "latent": ["5", 1],
                    "audio": ["40", 0],
                    "frame_idx": 0,
                },
            }
            cur_pos = ["41", 0]

    ext_vid = str(r_single.get("extend_video") or "").strip()
    if ext_vid:
        try:
            ov = int(round(float(merged.get("extend_overlap_frames") or 22)))
        except Exception:
            ov = 22
        if ov not in (22, 39, 56):
            ov = 22
        ext_meta = (media_meta or {}).get("extend_video") or {}
        ext_dur = float(ext_meta.get("duration_sec") or 0.0)
        ext_has_audio = bool(ext_meta.get("has_audio", False))
        ov_sec = ov / 24.0
        graph["45"] = {"class_type": "LoadVideo", "inputs": {"file": ext_vid}}
        vid_src: Any = ["45", 0]
        if ext_dur > ov_sec + 0.1:
            graph["46"] = {
                "class_type": "Video Slice",
                "inputs": {
                    "video": ["45", 0],
                    "start_time": round(max(0.0, ext_dur - ov_sec), 3),
                    "duration": round(ov_sec + 0.05, 3),
                    "strict_duration": False,
                },
            }
            vid_src = ["46", 0]
        graph["47"] = {"class_type": "GetVideoComponents", "inputs": {"video": vid_src}}
        guide_in: Dict[str, Any] = {
            "positive": list(cur_pos),
            "vae": ["3", 0],
            "latent": ["5", 1],
            "image": ["47", 0],
            "frame_idx": 0,
        }
        if ext_has_audio:
            guide_in["audio_vae"] = ["4", 0]
            guide_in["audio"] = ["47", 1]
        graph["48"] = {"class_type": "MiniMaxH3AddGuide", "inputs": guide_in}
        cur_pos = ["48", 0]

    graph["6"].setdefault("inputs", {})["conditioning"] = cur_pos


def compile_comfy_graph(
    recipe: Dict[str, Any],
    user_params: Dict[str, Any],
    seed: int,
    prefix: str,
    remote_images: Optional[List[str]] = None,
    remote_single_images: Optional[Dict[str, str]] = None,
    media_meta: Optional[Dict[str, Dict[str, Any]]] = None,
) -> Dict[str, Any]:
    comfy_cfg = recipe.get("comfy") or {}
    merged = _input_defaults(recipe)
    for k, v in (user_params or {}).items():
        if v is not None:
            merged[k] = v
    if remote_images and not merged.get("images"):
        merged["images"] = list(remote_images)
    for sk, sv in (remote_single_images or {}).items():
        if sv and not merged.get(sk):
            merged[sk] = sv

    width, height = _resolve_dimensions(recipe, merged)
    vars_map: Dict[str, Any] = dict(recipe.get("defaults") or {})
    vars_map.update(merged)
    vars_map["width"] = width
    vars_map["height"] = height
    vars_map["seed"] = int(seed)
    vars_map["seed_plus_1"] = int(seed) + 1
    vars_map["prefix"] = prefix
    vars_map.setdefault("negative_prompt", "")
    vars_map.setdefault("prompt", "")
    vars_map["video_length"] = _snap_minimax_video_frames(merged.get("duration_sec", 5))
    try:
        vars_map["max_seconds_float"] = float(merged.get("max_seconds") or 0.0)
    except Exception:
        vars_map["max_seconds_float"] = 0.0
    try:
        vars_map["max_duration_float"] = float(merged.get("max_duration") or 60.0)
    except Exception:
        vars_map["max_duration_float"] = 60.0
    try:
        vars_map["cfg_float"] = float(merged.get("cfg") if merged.get("cfg") is not None else 1.7)
    except Exception:
        vars_map["cfg_float"] = 1.7
    try:
        vars_map["top_k_int"] = int(round(float(merged.get("top_k") or 50)))
    except Exception:
        vars_map["top_k_int"] = 50

    builder_name = str(comfy_cfg.get("builder") or "").strip()
    if builder_name == "scail2_segments":
        return _build_scail2_graph(
            recipe=recipe,
            merged=merged,
            vars_map=vars_map,
            seed=seed,
            prefix=prefix,
            remote_single_images=remote_single_images,
            media_meta=media_meta,
        )
    if builder_name == "minimax_h3_tiled_upscale":
        return _build_minimax_h3_upscale_graph(
            recipe=recipe,
            merged=merged,
            seed=seed,
            prefix=prefix,
            remote_single_images=remote_single_images,
            media_meta=media_meta,
        )
    if builder_name == "viggle_remake":
        return _build_viggle_remake_graph(
            recipe=recipe,
            merged=merged,
            seed=seed,
            prefix=prefix,
            remote_images=remote_images,
            remote_single_images=remote_single_images,
            media_meta=media_meta,
        )
    if builder_name == "minimax_h3_dub":
        return _build_minimax_h3_dub_graph(
            recipe=recipe,
            merged=merged,
            seed=seed,
            prefix=prefix,
            remote_single_images=remote_single_images,
            media_meta=media_meta,
        )

    graph = copy.deepcopy(comfy_cfg.get("graph") or {})
    if not graph:
        raise ValueError(f"Recipe {recipe.get('id')} has empty comfy.graph")
    try:
        steps_i = max(1, int(round(float(vars_map.get("steps") or 8))))
    except Exception:
        steps_i = 8
    try:
        denoise_f = max(0.05, min(1.0, float(vars_map.get("denoise") if vars_map.get("denoise") is not None else 0.65)))
    except Exception:
        denoise_f = 0.65
    vars_map["img2img_start_step"] = max(0, min(steps_i - 1, int(round(steps_i * (1.0 - denoise_f)))))
    for idx_im, im_name in enumerate(remote_images or [], start=1):
        vars_map[f"image_{idx_im}"] = im_name
    for sk, sv in (remote_single_images or {}).items():
        if sv:
            vars_map[sk] = sv

    macros = comfy_cfg.get("macros") or {}

    # 1. Conditional branches (prune inactive nodes, patch active nodes)
    for cond in macros.get("conditional") or []:
        branch = _eval_conditional_branch(cond, merged)
        for nid in branch.get("remove_nodes") or []:
            graph.pop(str(nid), None)
        for nid, patch in (branch.get("patch_nodes") or {}).items():
            snid = str(nid)
            if snid not in graph:
                continue
            p_in = patch.get("inputs") or {}
            graph[snid].setdefault("inputs", {}).update(copy.deepcopy(p_in))

    # 2. Image list macro (supports total_pixels, none, multiple_32, stretch_multiple_32, reference_latent_chain)
    img_macro = macros.get("image_list")
    if img_macro:
        param_key = str(img_macro.get("param", ""))
        imgs = list(remote_images or [])
        if param_key and param_key != "images" and not merged.get(param_key):
            imgs = []
        target_node = str(img_macro.get("target_node", ""))
        scale_mode = str(img_macro.get("scale_mode") or "total_pixels").strip().lower()
        nid_cursor = int(img_macro.get("node_id_start", 200))
        if scale_mode == "reference_latent_chain" and imgs:
            guider_id = str(img_macro.get("guider_node") or "")
            if guider_id in graph:
                vae_ref = list(img_macro.get("vae_ref") or ["3", 0])
                cur_pos = list(img_macro.get("pos_ref") or ["4", 0])
                cur_neg = list(img_macro.get("neg_ref") or ["5", 0])
                megapixels = float(img_macro.get("megapixels", 1.0))
                res_steps = int(img_macro.get("resolution_steps", 8))
                for img_name in imgs:
                    load_id = str(nid_cursor)
                    scale_id = str(nid_cursor + 1)
                    enc_id = str(nid_cursor + 2)
                    rpos_id = str(nid_cursor + 3)
                    rneg_id = str(nid_cursor + 4)
                    nid_cursor += 5
                    graph[load_id] = {"class_type": "LoadImage", "inputs": {"image": img_name}}
                    graph[scale_id] = {
                        "class_type": "ImageScaleToTotalPixels",
                        "inputs": {
                            "image": [load_id, 0],
                            "upscale_method": "lanczos",
                            "megapixels": megapixels,
                            "resolution_steps": res_steps,
                        },
                    }
                    graph[enc_id] = {"class_type": "VAEEncode", "inputs": {"pixels": [scale_id, 0], "vae": list(vae_ref)}}
                    graph[rpos_id] = {"class_type": "ReferenceLatent", "inputs": {"conditioning": list(cur_pos), "latent": [enc_id, 0]}}
                    graph[rneg_id] = {"class_type": "ReferenceLatent", "inputs": {"conditioning": list(cur_neg), "latent": [enc_id, 0]}}
                    cur_pos = [rpos_id, 0]
                    cur_neg = [rneg_id, 0]
                g_in = graph[guider_id].setdefault("inputs", {})
                g_in["positive"] = cur_pos
                g_in["negative"] = cur_neg
        elif target_node in graph and imgs:
            prefix_key = str(img_macro.get("input_prefix", "images.image_"))
            start_idx = int(img_macro.get("start_index", 1))
            megapixels = float(img_macro.get("megapixels", 1.0))
            res_steps = int(img_macro.get("resolution_steps", 32))
            extra_targets = list(img_macro.get("extra_targets") or [])
            for i, img_name in enumerate(imgs):
                load_id = str(nid_cursor)
                graph[load_id] = {"class_type": "LoadImage", "inputs": {"image": img_name}}
                if scale_mode == "none":
                    out_ref = [load_id, 0]
                    nid_cursor += 1
                elif scale_mode in ("multiple_32", "stretch_multiple_32"):
                    scale_id = str(nid_cursor + 1)
                    nid_cursor += 2
                    rtype = "stretch to multiple" if scale_mode == "stretch_multiple_32" else "scale to multiple"
                    smethod = "lanczos" if scale_mode == "stretch_multiple_32" else "area"
                    graph[scale_id] = {
                        "class_type": "ResizeImageMaskNode",
                        "inputs": {
                            "input": [load_id, 0],
                            "resize_type": rtype,
                            "resize_type.multiple": res_steps,
                            "scale_method": smethod,
                        },
                    }
                    out_ref = [scale_id, 0]
                else:
                    scale_id = str(nid_cursor + 1)
                    nid_cursor += 2
                    graph[scale_id] = {
                        "class_type": "ImageScaleToTotalPixels",
                        "inputs": {
                            "image": [load_id, 0],
                            "upscale_method": "lanczos",
                            "megapixels": megapixels,
                            "resolution_steps": res_steps,
                        },
                    }
                    out_ref = [scale_id, 0]
                graph[target_node].setdefault("inputs", {})[f"{prefix_key}{start_idx + i}"] = list(out_ref)
                for et in extra_targets:
                    et_nid = str(et.get("target_node") or "")
                    if et_nid not in graph:
                        continue
                    only_first = bool(et.get("first_only", False))
                    if only_first and i > 0:
                        continue
                    if et.get("input_name"):
                        graph[et_nid].setdefault("inputs", {})[str(et["input_name"])] = list(out_ref)
                    elif et.get("input_prefix"):
                        es = int(et.get("start_index", 1))
                        use_raw = bool(et.get("raw_load_node", False))
                        ref_to_use = [load_id, 0] if use_raw else list(out_ref)
                        graph[et_nid].setdefault("inputs", {})[f"{et['input_prefix']}{es + i}"] = ref_to_use

    # 3. LoRA chain macros (supports single lora_chain dict and lora_chains list)
    chain_list: List[Dict[str, Any]] = []
    if macros.get("lora_chain"):
        chain_list.append(macros["lora_chain"])
    for c in macros.get("lora_chains") or []:
        chain_list.append(c)
    for lcfg in chain_list:
        _apply_lora_chain_macro(graph, merged, lcfg)

    # 4. Substitute scalar placeholders across all nodes
    graph = _subst_placeholders(graph, vars_map)

    # 4a. MiniMax Music 3 non-tiled VAE option & MiniMax H3 extend/audio anchors
    if str(recipe.get("id") or "") == "colab_minimax_music3" and not bool(merged.get("tiled_decode", True)):
        n8 = graph.get("8")
        if isinstance(n8, dict) and n8.get("class_type") == "VAEDecodeAudioTiled":
            n8_in = n8.get("inputs") or {}
            graph["8"] = {
                "class_type": "VAEDecodeAudio",
                "inputs": {"samples": n8_in.get("samples", ["7", 0]), "vae": n8_in.get("vae", ["3", 0])},
            }

    _apply_minimax_h3_extend_and_audio(graph, recipe, merged, remote_single_images=remote_single_images, media_meta=media_meta)

    # 4b. Apply optional native two-pass 3D latent upscaling for MiniMax H3 video
    _apply_minimax_h3_two_pass(graph, recipe, merged, vars_map, seed)

    # 5. Defensive normalization for ComfyUI V3 DynamicCombo inputs
    for node in graph.values():
        if not isinstance(node, dict):
            continue
        ct = str(node.get("class_type") or "")
        inputs = node.get("inputs")
        if ct == "ReferenceMultiLatent":
            if isinstance(inputs, dict) and str(inputs.get("resolution") or "").strip() == "resize":
                if inputs.get("resolution.megapixels") in (None, ""):
                    inputs["resolution.megapixels"] = 1.0
        elif ct == "SaveVideo":
            if isinstance(inputs, dict) and str(inputs.get("format") or "").strip() == "mp4":
                if inputs.get("format.codec") in (None, ""):
                    inputs["format.codec"] = "h264"
        elif ct == "SaveAudioAdvanced":
            if isinstance(inputs, dict):
                fmt = str(inputs.get("format") or "mp3").strip().lower()
                if fmt == "mp3":
                    inputs.setdefault("format.quality", "V0")
                else:
                    inputs.pop("format.quality", None)

    return graph


def extract_required_assets(graph: Dict[str, Any]) -> List[Dict[str, str]]:
    seen = set()
    items: List[Dict[str, str]] = []
    for _, node in sorted(graph.items(), key=lambda kv: str(kv[0])):
        if not isinstance(node, dict):
            continue
        ct = node.get("class_type", "")
        inputs = node.get("inputs") or {}
        for match_ct, field, subdir in NODE_ASSET_FIELDS:
            if ct == match_ct:
                val = inputs.get(field)
                if isinstance(val, str) and val.strip() and "{{" not in val:
                    fn = val.strip()
                    key = (subdir, fn)
                    if key not in seen:
                        seen.add(key)
                        items.append({"filename": fn, "subdir": subdir})
    return items


def extract_required_node_types(graph: Dict[str, Any]) -> List[str]:
    seen = set()
    for node in (graph or {}).values():
        if not isinstance(node, dict):
            continue
        ct = str(node.get("class_type") or "").strip()
        if ct:
            seen.add(ct)
    return sorted(seen)


# ---------------------------------------------------------------------------
# Engine 2B helper: Native C++20/CUDA Tela routing & CLI compilation
# ---------------------------------------------------------------------------

_IDEOGRAM_MAGIC_PROMPT_LORA = "qwen3vl_8b_ideogram_4.6_magic_prompt_lora_bf16.safetensors"


def _snap_dim_32(val: Any, default: int = 1024) -> int:
    try:
        n = int(round(float(val)))
    except Exception:
        n = default
    return max(256, int(round(n / 32.0)) * 32)


def _infer_tela_quant(filename: str, kind: str) -> str:
    fn = (filename or "").lower()
    if kind == "dit":
        if "nvfp4" in fn:
            return "nvfp4"
        if "w4a8" in fn or "int4" in fn:
            return "w4a8"
        if "bf16" in fn:
            return "bf16"
        return "int8"
    if kind == "text":
        if "nvfp4" in fn:
            return "nvfp4a8"
        if "w4a8" in fn or "int4" in fn:
            return "w4a8"
        if "bf16" in fn:
            return "bf16"
        return "int8"
    if kind == "vae_dec":
        return "fp16" if "fp16" in fn else "int8"
    return "int8"


def select_colab_runtime(recipe: Dict[str, Any], merged: Dict[str, Any], gpu_type: str) -> Tuple[str, str]:
    rid = str(recipe.get("id") or "").strip()
    req_mode = str(merged.get("runtime_backend") or "auto").strip().lower()
    gpu = str(gpu_type or "L4").strip().upper()
    if rid not in TELA_SUPPORTED_RECIPES or req_mode == "comfyui":
        return ("comfyui", "")

    defaults = dict(recipe.get("defaults") or {})
    incompat = ""
    if gpu not in TELA_SUPPORTED_GPUS:
        incompat = f"Tela 预编译引擎仅支持 L4/G4，当前卡型 {gpu}"
    elif rid == "colab_seedvr2_upscale" and str(merged.get("upscale_engine") or "seedvr2").strip().lower() != "seedvr2":
        incompat = "ESRGAN 放大仅支持 ComfyUI"
    elif rid == "colab_relayvsr_upscale" and float(merged.get("max_seconds") or 0) > 0:
        incompat = "RelayVSR 片段截取 (max_seconds>0) 由 ComfyUI 执行"
    elif rid in ("colab_minimax_h3", "colab_minimax_h3_video", "colab_minimax_h3_r2v", "colab_minimax_h3_dub"):
        dm = str(merged.get("diffusion_model") or defaults.get("diffusion_model") or "").lower()
        te = str(merged.get("text_encoder") or defaults.get("text_encoder") or "").lower()
        vae_nm = str(merged.get("vae") or defaults.get("vae") or "").lower()
        if "dasiwa" in dm:
            incompat = "DaSiWa 4-bit 融合模型尚在 Tela 适配中 (Issue #416)"
        elif gpu == "L4" and ("nvfp4" in dm or "nvfp4" in te):
            incompat = "NVFP4 权重在 Tela 中仅支持 Blackwell (G4)"
        elif "sol_vae" in vae_nm:
            incompat = "Sol VAE 自定义解码器在自动模式下回退 ComfyUI"
    elif rid == "colab_viggle_remake":
        dm = str(merged.get("diffusion_model") or defaults.get("diffusion_model") or "").lower()
        te = str(merged.get("text_encoder") or defaults.get("text_encoder") or "").lower()
        if "viggle" not in dm:
            incompat = "非 Viggle 独立融合底模走 ComfyUI LoraLoaderBypassModelOnly 管线"
        elif gpu == "L4" and ("nvfp4" in dm or "nvfp4" in te):
            incompat = "NVFP4 权重在 Tela 中仅支持 Blackwell (G4)"
    elif rid == "colab_ideogram46":
        for item in merged.get("loras") or []:
            if isinstance(item, dict) and abs(float(item.get("strength_clip") or 0.0)) > 1e-6:
                incompat = "Ideogram CLIP LoRA 权重仅 ComfyUI 支持"
                break

    if incompat:
        if req_mode == "tela":
            raise ValueError(f"无法强制使用 Tela 引擎：{incompat}（请切换推理引擎为「自动」或「ComfyUI」，或切换 L4/G4 显卡）")
        return ("comfyui", f"自动回退 ComfyUI：{incompat}")

    note = "使用 Tela C++20/CUDA 引擎加速"
    if rid == "colab_ideogram46" and bool(merged.get("use_magic_prompt", False)):
        note = "Tela 直通模式已跳过 MagicPrompt 扩写，如需 MagicPrompt 请选 ComfyUI"
    return ("tela", note)


def extract_tela_required_assets(
    recipe: Dict[str, Any],
    merged: Dict[str, Any],
    sample_graph: Dict[str, Any],
) -> List[Dict[str, str]]:
    rid = str(recipe.get("id") or "")
    defaults = dict(recipe.get("defaults") or {})
    if rid == "colab_viggle_remake":
        mode = str(merged.get("mode") or "swap").strip().lower()
        if mode not in ("swap", "edit"):
            mode = "swap"
        dm = str(merged.get("diffusion_model") or defaults.get("diffusion_model") or f"viggle-remake-{mode}-int4.safetensors").strip()
        if mode == "edit" and "swap" in dm.lower():
            dm = dm.replace("swap", "edit")
        elif mode == "swap" and "edit" in dm.lower():
            dm = dm.replace("edit", "swap")
        te = str(merged.get("text_encoder") or defaults.get("text_encoder") or "qwen3vl_32b_minimax_h3_int8_convrot.safetensors").strip()
        vae_vid = str(merged.get("vae") or defaults.get("vae") or "minimax_h3_video_vae_int8_convrot.safetensors").strip()
        vae_aud = str(merged.get("audio_vae") or defaults.get("audio_vae") or "minimax_h3_audio_vae_fp32.safetensors").strip()
        return [
            {"filename": dm, "subdir": "diffusion_models"},
            {"filename": te, "subdir": "text_encoders"},
            {"filename": vae_vid, "subdir": "vae"},
            {"filename": vae_aud, "subdir": "vae"},
        ]
    assets = extract_required_assets(sample_graph)
    if rid == "colab_ideogram46":
        assets = [a for a in assets if a.get("filename") != _IDEOGRAM_MAGIC_PROMPT_LORA]
    return assets


def _append_tela_loras(cmd: List[str], loras: Any, dit_q: str, canon_fn) -> None:
    lora_mode = "branch" if dit_q in ("w4a8", "nvfp4") else "fold"
    added = False
    for item in loras or []:
        if not isinstance(item, dict):
            continue
        raw_name = str(item.get("name") or "").strip()
        if not raw_name:
            continue
        try:
            strength = float(item.get("strength", 1.0))
        except Exception:
            strength = 1.0
        cmd.extend(["--lora", f"{canon_fn(raw_name)}:{strength:g}:{lora_mode}"])
        added = True
    if not added:
        cmd.extend(["--lora", "none"])


def compile_tela_command(
    recipe: Dict[str, Any],
    merged: Dict[str, Any],
    seed: int,
    out_path: str,
    remote_image_names: Optional[List[str]] = None,
    remote_single_images: Optional[Dict[str, str]] = None,
    gpu_type: str = "L4",
    canon_rewrite: Optional[Dict[str, str]] = None,
    models_dir: str = TELA_MODELS_DIR,
    input_dir: str = "/content/studio_input",
    tela_bin: str = "~/.local/bin/tela",
) -> List[str]:
    rid = str(recipe.get("id") or "").strip()
    defaults = dict(recipe.get("defaults") or {})
    rw = canon_rewrite or {}

    def canon(fn: Any) -> str:
        s = str(fn or "").strip()
        return str(rw.get(s, s) or s).strip()

    raw_w, raw_h = _resolve_dimensions(recipe, merged)
    width, height = _snap_dim_32(raw_w, 1024), _snap_dim_32(raw_h, 1024)
    gpu = str(gpu_type or "L4").strip().upper()
    seed_i = int(seed) if int(seed) >= 0 else -1
    r_imgs = list(remote_image_names or [])
    r_single = dict(remote_single_images or {})

    cmd: List[str] = [tela_bin, "render", "--models", models_dir, "--preview", "off"]

    if rid == "colab_minimax_h3":
        dm = canon(merged.get("diffusion_model") or defaults.get("diffusion_model") or "minimax_h3_image_pruned_int8_convrot.safetensors")
        te = canon(merged.get("text_encoder") or defaults.get("text_encoder") or "qwen3vl_32b_minimax_h3_int8_convrot.safetensors")
        vae = canon(merged.get("vae") or defaults.get("vae") or "minimax_h3_image_vae_fp16.safetensors")
        dit_q = _infer_tela_quant(dm, "dit")
        txt_q = _infer_tela_quant(te, "text")
        cmd.extend([
            "--checkpoint", dm,
            "--text-encoder", te,
            "--quant", f"dit={dit_q}",
            "--quant", f"text={txt_q}",
            "--image-vae", f"{models_dir}/vae/{vae}",
        ])
        if gpu == "L4":
            cmd.extend(["--vram-budget", "20gb"])
        _append_tela_loras(cmd, merged.get("loras"), dit_q, canon)
        for rimg in r_imgs:
            cmd.extend(["--ref", f"{input_dir}/{rimg}"])
        sampler = str(merged.get("sampler_name") or "euler").strip() or "euler"
        cmd.extend([
            "--sampler", sampler,
            "--cfg", "1.0",
            "--size", f"{width}x{height}",
            "--seed", str(seed_i),
            "--prompt", str(merged.get("prompt") or ""),
            "-o", out_path,
        ])
        return cmd

    if rid in ("colab_minimax_h3_video", "colab_minimax_h3_r2v"):
        fallback_dm = "minimax_h3_ref2va_pruned_int8_convrot.safetensors" if rid == "colab_minimax_h3_r2v" else "minimax_h3_fl2va_pruned_int8_convrot.safetensors"
        dm = canon(merged.get("diffusion_model") or defaults.get("diffusion_model") or fallback_dm)
        te = canon(merged.get("text_encoder") or defaults.get("text_encoder") or "qwen3vl_32b_minimax_h3_int8_convrot.safetensors")
        vae = canon(merged.get("vae") or defaults.get("vae") or "minimax_h3_video_vae_int8_convrot.safetensors")
        dit_q = _infer_tela_quant(dm, "dit")
        txt_q = _infer_tela_quant(te, "text")
        vdec_q = _infer_tela_quant(vae, "vae_dec")
        cmd.extend([
            "--checkpoint", dm,
            "--text-encoder", te,
            "--video-vae", f"{models_dir}/vae/{vae}",
            "--quant", f"dit={dit_q}",
            "--quant", f"text={txt_q}",
            "--quant", f"vae-video-dec={vdec_q}",
        ])
        if gpu == "L4":
            cmd.extend(["--vram-budget", "20gb"])
        frames = _snap_minimax_video_frames(merged.get("duration_sec", 5))
        is_windowed = frames > 243
        has_extend = bool(r_single.get("extend_video"))
        spark_on = bool(merged.get("tela_spark", True))
        cmd.extend(["--spark", "on" if spark_on else "off"])
        two_pass = bool(merged.get("two_pass_upscale", False))
        spectral_on = bool(merged.get("tela_spectral", False)) and (not two_pass) and (not is_windowed) and (not has_extend)
        if spectral_on:
            cmd.extend(["--spectral", "on"])
        _append_tela_loras(cmd, merged.get("loras"), dit_q, canon)
        if has_extend:
            try:
                ov = int(round(float(merged.get("extend_overlap_frames") or 22)))
            except Exception:
                ov = 22
            if ov not in (22, 39, 56):
                ov = 22
            ext_spec = f"{input_dir}/{r_single['extend_video']}:{ov}"
            if two_pass:
                ext_spec += ":soft"
            cmd.extend(["--extend", ext_spec])
        if rid == "colab_minimax_h3_video":
            if r_single.get("source_image"):
                cmd.extend(["--first-frame", f"{input_dir}/{r_single['source_image']}"])
            if r_single.get("end_image"):
                cmd.extend(["--last-frame", f"{input_dir}/{r_single['end_image']}"])
        else:
            ref_sz = str(merged.get("ref_image_size") or "match").strip().lower()
            if ref_sz not in ("match", "max"):
                ref_sz = "match"
            for rimg in r_imgs:
                cmd.extend(["--ref", f"{input_dir}/{rimg}:{ref_sz}"])
        if is_windowed:
            cmd.extend(["--window-frames", "124", "--window-overlap", "22", "--window-blend", "warmup:4:5", "--window-rope", "local"])
        amode = str(merged.get("audio_mode") or "generate").strip().lower()
        ref_aud = str(r_single.get("reference_audio") or "").strip()
        audio_arg = "generate"
        if amode == "clone" and ref_aud:
            cmd.extend(["--ref", f"{input_dir}/{ref_aud}"])
            audio_arg = "generate"
        elif amode == "forced" and ref_aud:
            audio_arg = f"{input_dir}/{ref_aud}"
        elif amode == "none":
            audio_arg = "none"
        try:
            steps = max(3, min(30, int(round(float(merged.get("steps") or 8)))))
        except Exception:
            steps = 8
        cmd.extend([
            "--sampler", "res_multistep",
            "--steps", str(steps),
            "--cfg", "1.0",
            "--size", f"{width}x{height}",
            "--frames", str(frames),
            "--audio", audio_arg,
            "--seed", str(seed_i),
        ])
        if two_pass and (not is_windowed):
            up_m = canon(merged.get("latent_upscaler") or defaults.get("latent_upscaler") or "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors")
            scale = str(merged.get("upscale_scale") or "1.5").strip() or "1.5"
            try:
                p2_req = max(1, int(round(float(merged.get("pass2_steps") if merged.get("pass2_steps") is not None else 2))))
            except Exception:
                p2_req = 2
            s2 = min(p2_req, max(1, steps - 2))
            s1 = max(2, steps - s2)
            cmd.extend(["--latent-upscaler", f"{up_m}:{s1}+{s2}:x{scale}"])
        cmd.extend(["--prompt", str(merged.get("prompt") or ""), "-o", out_path])
        return cmd

    if rid == "colab_viggle_remake":
        mode = str(merged.get("mode") or "swap").strip().lower()
        if mode not in ("swap", "edit"):
            mode = "swap"
        raw_dm = str(merged.get("diffusion_model") or defaults.get("diffusion_model") or f"viggle-remake-{mode}-int4.safetensors").strip()
        if mode == "edit" and "swap" in raw_dm.lower():
            raw_dm = raw_dm.replace("swap", "edit")
        elif mode == "swap" and "edit" in raw_dm.lower():
            raw_dm = raw_dm.replace("edit", "swap")
        dm = canon(raw_dm)
        te = canon(merged.get("text_encoder") or defaults.get("text_encoder") or "qwen3vl_32b_minimax_h3_int8_convrot.safetensors")
        vae = canon(merged.get("vae") or defaults.get("vae") or "minimax_h3_video_vae_int8_convrot.safetensors")
        dit_q = _infer_tela_quant(dm, "dit")
        txt_q = _infer_tela_quant(te, "text")
        vdec_q = _infer_tela_quant(vae, "vae_dec")
        cmd.extend([
            "--preset", "viggle-remake",
            "--checkpoint", dm,
            "--text-encoder", te,
            "--video-vae", f"{models_dir}/vae/{vae}",
            "--quant", f"dit={dit_q}",
            "--quant", f"text={txt_q}",
            "--quant", f"vae-video-dec={vdec_q}",
        ])
        if gpu == "L4":
            cmd.extend(["--vram-budget", "20gb"])
        if mode == "edit":
            cmd.extend(["--knots", "1.0,0.983607,0.96,0.923077,0.857143,0.705882,0.0"])
        src_vid = r_single.get("source_video") or str(merged.get("source_video") or "source.mp4")
        cmd.extend(["--ref", f"{input_dir}/{src_vid}"])
        for rimg in r_imgs[:4]:
            cmd.extend(["--ref", f"{input_dir}/{rimg}"])
        raw_pins = str(merged.get("pins") or "").strip()
        if raw_pins:
            clean_pins = ",".join([tok for tok in re.split(r"[\s,]+", raw_pins) if tok])
            if clean_pins:
                cmd.extend(["--pins", clean_pins])
        try:
            short_edge = 736 if int(round(float(merged.get("short_edge") or 480))) >= 736 else 480
        except Exception:
            short_edge = 480
        if short_edge == 736:
            cmd.extend(["--size", "1280x736"])
        try:
            kf_until = max(0.0, min(1.0, float(merged.get("keyframe_until") if merged.get("keyframe_until") is not None else 0.9)))
        except Exception:
            kf_until = 0.9
        frames = _snap_viggle_frames(merged.get("frames") or 124)
        cmd.extend([
            "--keyframe-until", f"{kf_until:g}",
            "--frames", str(frames),
            "--seed", str(seed_i),
            "--prompt", str(merged.get("prompt") or ""),
            "-o", out_path,
        ])
        return cmd

    if rid == "colab_minimax_h3_dub":
        dm = canon(merged.get("diffusion_model") or defaults.get("diffusion_model") or "minimax_h3_ref2va_pruned_int8_convrot.safetensors")
        te = canon(merged.get("text_encoder") or defaults.get("text_encoder") or "qwen3vl_32b_minimax_h3_int8_convrot.safetensors")
        vae = canon(merged.get("vae") or defaults.get("vae") or "minimax_h3_video_vae_int8_convrot.safetensors")
        dit_q = _infer_tela_quant(dm, "dit")
        txt_q = _infer_tela_quant(te, "text")
        vdec_q = _infer_tela_quant(vae, "vae_dec")
        cmd.extend([
            "--checkpoint", dm,
            "--text-encoder", te,
            "--video-vae", f"{models_dir}/vae/{vae}",
            "--quant", f"dit={dit_q}",
            "--quant", f"text={txt_q}",
            "--quant", f"vae-video-dec={vdec_q}",
            "--spark", "on",
        ])
        if gpu == "L4":
            cmd.extend(["--vram-budget", "20gb"])
        _append_tela_loras(cmd, merged.get("loras"), dit_q, canon)
        src_vid = r_single.get("source_video") or str(merged.get("source_video") or "source.mp4")
        cmd.extend(["--dub", f"{input_dir}/{src_vid}"])
        if r_single.get("reference_audio"):
            cmd.extend(["--ref", f"{input_dir}/{r_single['reference_audio']}"])
        try:
            steps = max(3, min(30, int(round(float(merged.get("steps") or 8)))))
        except Exception:
            steps = 8
        cmd.extend([
            "--audio", "generate",
            "--steps", str(steps),
            "--seed", str(seed_i),
            "--prompt", str(merged.get("prompt") or ""),
            "-o", out_path,
        ])
        return cmd

    if rid == "colab_ideogram46":
        dm = canon(merged.get("diffusion_model") or defaults.get("diffusion_model") or "ideogram_4.6_int8_convrot.safetensors")
        te = canon(merged.get("text_encoder") or defaults.get("text_encoder") or "qwen3vl_8b_int8_convrot.safetensors")
        vae = canon(merged.get("vae") or defaults.get("vae") or "flux2-vae.safetensors")
        dit_q = _infer_tela_quant(dm, "dit")
        txt_q = _infer_tela_quant(te, "text")
        cmd.extend([
            "--checkpoint", dm,
            "--text-encoder", te,
            "--vae", f"{models_dir}/vae/{vae}",
            "--quant", f"dit={dit_q}",
            "--quant", f"text={txt_q}",
        ])
        if gpu == "L4":
            cmd.extend(["--vram-budget", "20gb"])
        _append_tela_loras(cmd, merged.get("loras"), dit_q, canon)
        for rimg in r_imgs:
            cmd.extend(["--ref", f"{input_dir}/{rimg}"])
        use_snap = bool(merged.get("use_snapback", True))
        if len(r_imgs) == 1 and use_snap:
            cmd.extend(["--snapback", "on"])
        else:
            cmd.extend(["--size", f"{width}x{height}"])
            if len(r_imgs) > 0:
                cmd.extend(["--snapback", "off"])
        try:
            steps = max(6, min(24, int(round(float(merged.get("steps") or 12)))))
        except Exception:
            steps = 12
        cmd.extend([
            "--steps", str(steps),
            "--seed", str(seed_i),
            "--prompt", str(merged.get("prompt") or ""),
            "-o", out_path,
        ])
        return cmd

    if rid == "colab_seedvr2_upscale":
        src = r_single.get("source_image") or str(merged.get("source_image") or "source.png")
        m = canon(merged.get("seedvr2_model") or "seedvr2_7b_int8_convrot.safetensors")
        v = canon(defaults.get("seedvr2_vae") or "seedvr2_ema_vae_fp16.safetensors")
        try:
            sc = float(merged.get("scale") or 1.5)
        except Exception:
            sc = 1.5
        cmd.extend([
            "-i", f"{input_dir}/{src}",
            "--upscaler", f"{models_dir}/diffusion_models/{m}:x{sc:g}:vae={models_dir}/vae/{v}:color-fix=adain:seed={seed_i}",
        ])
        if gpu == "L4":
            cmd.extend(["--vram-budget", "20gb"])
        cmd.extend(["-o", out_path])
        return cmd

    if rid == "colab_relayvsr_upscale":
        src = r_single.get("source_video") or str(merged.get("source_video") or "source.mp4")
        fac = str(merged.get("upscale_factor") or "x2").strip().lower()
        if fac not in ("x2", "x4"):
            fac = "x2"
        m = canon(defaults.get("relayvsr_x4_model" if fac == "x4" else "relayvsr_x2_model") or ("relayvsr_x4_int8_convrot.safetensors" if fac == "x4" else "relayvsr_x2_lightx2v_int8_convrot.safetensors"))
        v = canon(defaults.get("relayvsr_x4_vae" if fac == "x4" else "relayvsr_x2_vae") or ("relayvsr_flash_vae_x4_fp32.safetensors" if fac == "x4" else "relayvsr_flash_vae_x2_fp32.safetensors"))
        try:
            det = float(merged.get("detail") if merged.get("detail") is not None else 1.0)
        except Exception:
            det = 1.0
        cmd.extend([
            "-i", f"{input_dir}/{src}",
            "--upscaler", f"{models_dir}/diffusion_models/{m}:{fac}:vae={models_dir}/vae/{v}:detail={det:g}:seed={seed_i}",
        ])
        if gpu == "L4":
            cmd.extend(["--vram-budget", "20gb"])
        cmd.extend(["-o", out_path])
        return cmd

    raise ValueError(f"Recipe {rid} is not supported by Tela engine")


# ---------------------------------------------------------------------------
# Engine 1: Aliyun Bailian (`bl`)
# ---------------------------------------------------------------------------


def build_bailian_cmd(spec: Dict[str, Any]) -> Tuple[List[str], Dict[str, Any]]:
    recipe = spec["recipe"]
    params = spec.get("params") or {}
    channel = spec.get("channel") or {}
    out_dir = spec["out_dir"]
    prefix = spec.get("prefix") or "studio"
    bl_bin = spec.get("bl_bin") or "bl"

    bl_cfg = recipe.get("bailian") or {}
    subcmd = list(bl_cfg.get("command") or ["image", "generate"])
    arg_map = bl_cfg.get("arg_map") or {}

    defaults = _input_defaults(recipe)
    merged = dict(defaults)
    for k, v in params.items():
        if v is not None:
            merged[k] = v

    channel_id = str(channel.get("id") or "default").strip()
    cmd = [bl_bin, "--config", channel_id] + subcmd

    # Repeat --image for image_list
    if "images" in arg_map:
        flag = arg_map["images"]
        for p in merged.get("images") or []:
            sp = str(p).strip()
            if sp:
                cmd.extend([flag, sp])

    for key, flag in arg_map.items():
        if key == "images":
            continue
        val = merged.get(key)
        if key == "model":
            sval = str(val or "").strip()
            if not sval or sval == "auto_default":
                continue
            cmd.extend([flag, sval])
            continue
        if key == "seed":
            try:
                ival = int(val)
            except Exception:
                continue
            if ival < 0:
                continue
            cmd.extend([flag, str(ival)])
            continue
        if isinstance(val, bool):
            cmd.extend([flag, "true" if val else "false"])
            continue
        if val is None:
            continue
        sval = str(val).strip()
        if not sval:
            continue
        cmd.extend([flag, sval])

    # Always disable watermark unless explicitly requested
    if "--watermark" not in cmd:
        cmd.extend(["--watermark", "false"])

    is_video_recipe = str(recipe.get("mediaType") or recipe.get("media_type") or "").strip().lower() == "video"
    if is_video_recipe:
        video_out_path = os.path.join(out_dir, f"{prefix}.mp4")
        cmd.extend(["--download", video_out_path, "--output", "json"])
    else:
        cmd.extend(["--output", "json", "--out-dir", out_dir, "--out-prefix", prefix])

    meta = {
        "engine": "bailian_bl",
        "mediaType": "video" if is_video_recipe else "image",
        "recipeId": recipe.get("id"),
        "recipeName": recipe.get("name"),
        "channelId": channel_id,
        "channelLabel": channel.get("label") or channel_id,
        "model": merged.get("model") if merged.get("model") not in (None, "", "auto_default") else ("channel_default" if is_video_recipe else (channel.get("defaultImageModel") or "channel_default")),
        "prompt": merged.get("prompt", ""),
        "negativePrompt": merged.get("negative_prompt", ""),
        "size": merged.get("size") or merged.get("ratio") or "",
        "seed": merged.get("seed", -1),
        "n": merged.get("n", 1),
        "watermark": bool(merged.get("watermark", False)),
    }
    return cmd, meta


def parse_bailian_stderr_warnings(stderr_text: str) -> List[str]:
    warnings: List[str] = []
    for raw_line in (stderr_text or "").splitlines():
        line = raw_line.strip()
        if not line:
            continue
        if line.startswith("{"):
            try:
                obj = json.loads(line)
                if isinstance(obj, dict) and (obj.get("level") == "warning" or "fallback" in line.lower() or obj.get("warning")):
                    warnings.append(str(obj.get("message") or obj.get("warning") or line))
                    continue
            except Exception:
                pass
        low = line.lower()
        if "fallback" in low or "warning" in low or "warn" in low:
            warnings.append(line)
    return warnings


def run_bailian_job(spec: Dict[str, Any]) -> None:
    out_dir = spec["out_dir"]
    log_path = spec.get("log_path")
    os.makedirs(out_dir, exist_ok=True)
    if log_path:
        os.makedirs(os.path.dirname(log_path), exist_ok=True)

    channel = spec.get("channel") or {}
    channel_id = str(channel.get("id") or "default").strip()
    base_url = str(channel.get("baseUrl") or "").strip()
    cmd, meta = build_bailian_cmd(spec)
    env = build_bailian_env(channel_id, base_url)

    emit("stage", status="running", label=f"云端生成中 ({channel.get('label') or channel_id})…", pct=20)
    before_files = set(os.listdir(out_dir)) if os.path.isdir(out_dir) else set()
    t0 = time.time()

    proc = subprocess.run(cmd, env=env, capture_output=True, text=True)
    elapsed = round(time.time() - t0, 2)

    if log_path:
        with open(log_path, "a", encoding="utf-8") as lf:
            lf.write(f"$ {' '.join(cmd)}\n")
            lf.write(f"--- RC={proc.returncode} ELAPSED={elapsed}s ---\n")
            if proc.stdout:
                lf.write("STDOUT:\n" + proc.stdout + "\n")
            if proc.stderr:
                lf.write("STDERR:\n" + proc.stderr + "\n")

    for w in parse_bailian_stderr_warnings(proc.stderr):
        emit("warning", code="bailian_warning", message=w)

    if proc.returncode != 0:
        err_msg = (proc.stderr or proc.stdout or f"bl exited with code {proc.returncode}").strip()
        # Keep error concise
        if len(err_msg) > 600:
            err_msg = err_msg[-600:]
        emit("error", message=err_msg)
        sys.exit(1)

    after_files = sorted(os.listdir(out_dir))
    is_video_recipe = str((spec.get("recipe") or {}).get("mediaType") or meta.get("mediaType") or "").strip().lower() == "video"
    seed_val = meta.get("seed", -1)
    try:
        seed_int = int(seed_val)
    except Exception:
        seed_int = -1

    if is_video_recipe:
        new_videos = []
        for name in after_files:
            if name in before_files:
                continue
            if name.lower().endswith(VIDEO_EXTS):
                new_videos.append(os.path.join(out_dir, name))
        if not new_videos:
            emit("error", message="百炼任务已返回但未生成本地视频文件")
            sys.exit(1)
        for seq, vid_path in enumerate(new_videos, start=1):
            vinfo = probe_video_meta(vid_path)
            sz = os.path.getsize(vid_path)
            item_meta = dict(meta)
            item_meta["mediaType"] = "video"
            item_meta["elapsedSec"] = elapsed
            item_meta["durationSec"] = vinfo["duration_sec"]
            item_meta["fps"] = vinfo["fps"]
            item_meta["hasAudio"] = vinfo["has_audio"]
            emit(
                "output_ready",
                seq=seq,
                kind="video",
                local_path=vid_path,
                filename=os.path.basename(vid_path),
                width=vinfo["width"],
                height=vinfo["height"],
                size_bytes=sz,
                elapsed_sec=elapsed,
                seed=seed_int,
                meta=item_meta,
            )
        emit("done", outputs_count=len(new_videos))
        return

    new_images = []
    for name in after_files:
        if name in before_files:
            continue
        low = name.lower()
        if low.endswith((".png", ".jpg", ".jpeg", ".webp")):
            new_images.append(os.path.join(out_dir, name))

    if not new_images:
        emit("error", message="百炼任务已返回但未生成本地图片文件")
        sys.exit(1)

    per_elapsed = round(elapsed / max(1, len(new_images)), 2)

    for seq, img_path in enumerate(new_images, start=1):
        w, h = get_image_size(img_path)
        sz = os.path.getsize(img_path)
        item_meta = dict(meta)
        item_meta["elapsedSec"] = per_elapsed
        emit(
            "output_ready",
            seq=seq,
            kind="image",
            local_path=img_path,
            filename=os.path.basename(img_path),
            width=w,
            height=h,
            size_bytes=sz,
            elapsed_sec=per_elapsed,
            seed=seed_int,
            meta=item_meta,
        )

    if len(new_images) >= 2:
        sheet_path = os.path.join(out_dir, "contact_sheet.jpg")
        res = make_contact_sheet(new_images, sheet_path)
        if res:
            sw, sh, ssz = res
            sheet_meta = dict(meta)
            sheet_meta["count"] = len(new_images)
            emit(
                "output_ready",
                seq=len(new_images) + 1,
                kind="contact_sheet",
                local_path=sheet_path,
                filename=os.path.basename(sheet_path),
                width=sw,
                height=sh,
                size_bytes=ssz,
                elapsed_sec=elapsed,
                seed=seed_int,
                meta=sheet_meta,
            )

    emit("done", outputs_count=len(new_images))


# ---------------------------------------------------------------------------
# Engine 2: Google Colab GPU + ComfyUI (`colab_comfy`)
# ---------------------------------------------------------------------------


def parse_colab_sessions(text: str) -> List[Dict[str, str]]:
    sessions: List[Dict[str, str]] = []
    pat = re.compile(r"^\[([^\]]+)\]\s+(\S+)\s*\|\s*Hardware:\s*([^|]+)\|\s*Shape:\s*([^|]+)\|\s*Variant:\s*([^|\n]+)")
    for raw in (text or "").splitlines():
        line = raw.strip()
        m = pat.match(line)
        if not m:
            continue
        name = m.group(1).strip()
        endpoint = m.group(2).strip()
        hw = m.group(3).strip()
        shape = m.group(4).strip()
        variant = m.group(5).strip()
        sessions.append(
            {
                "name": name,
                "endpoint": endpoint,
                "hardware": hw,
                "shape": shape,
                "variant": variant,
                "studioManaged": name.startswith("studio-"),
            }
        )
    return sessions


def parse_colab_usage(text: str) -> Dict[str, Any]:
    out: Dict[str, Any] = {"raw": (text or "").strip()}
    m_bal = re.search(r"Current balance:\s*([0-9.]+)", text or "")
    if m_bal:
        out["balance"] = float(m_bal.group(1))
    m_rate = re.search(r"Usage rate:\s*([0-9.]+)/hr", text or "")
    if m_rate:
        out["ratePerHour"] = float(m_rate.group(1))
    m_act = re.search(r"Active assignments:\s*(\d+)", text or "")
    if m_act:
        out["activeAssignments"] = int(m_act.group(1))
    return out


def _colab_log_has_recent_http(since_ts: float, status_code: str, log_path: Optional[str] = None) -> bool:
    path = log_path or os.environ.get("COLAB_CLI_LOG_PATH") or os.path.expanduser("~/.config/colab-cli/colab.log")
    code = str(status_code or "").strip()
    if not code or not os.path.isfile(path):
        return False
    try:
        st = os.stat(path)
        if st.st_mtime < since_ts - 2.0:
            return False
        with open(path, "r", encoding="utf-8", errors="replace") as f:
            if st.st_size > 65536:
                f.seek(st.st_size - 65536)
                f.readline()
            tail = f.read()
    except OSError:
        return False

    needles = (f'" {code} ', f"Response: {code} ", f"Error {code} ")
    if code == "503":
        needles = needles + ("503 Service Unavailable",)
    elif code == "412":
        needles = needles + ("412 Precondition Failed", "TooManyAssignments")

    for line in tail.splitlines():
        if not any(n in line for n in needles):
            continue
        if len(line) >= 19 and line[4:5] == "-" and line[7:8] == "-" and line[10:11] == " ":
            try:
                line_ts = time.mktime(time.strptime(line[:19], "%Y-%m-%d %H:%M:%S"))
                if line_ts >= since_ts - 2.0:
                    return True
                continue
            except Exception:
                pass
        return True
    return False


def _colab_log_has_recent_503(since_ts: float, log_path: Optional[str] = None) -> bool:
    return _colab_log_has_recent_http(since_ts, "503", log_path=log_path)


def _run_colab(
    args: List[str],
    log_fp=None,
    check: bool = True,
    timeout: Optional[int] = None,
    retries: int = 0,
) -> subprocess.CompletedProcess:
    cmd = ["colab", "--auth", "adc"] + args
    last_proc: Optional[subprocess.CompletedProcess] = None
    last_err = ""
    for attempt in range(max(0, retries) + 1):
        env = strip_proxy_env()
        if args and args[0] == "new":
            env.setdefault("COLAB_CLI_ASSIGN_RETRIES", "2")
            env.setdefault("COLAB_CLI_RETRY_BACKOFF", "6")
        try:
            p = subprocess.run(cmd, env=env, capture_output=True, text=True, timeout=timeout)
            last_proc = p
            if log_fp is not None:
                log_fp.write(f"$ {' '.join(cmd)} (rc={p.returncode})\n")
                if p.stdout:
                    log_fp.write(p.stdout + ("\n" if not p.stdout.endswith("\n") else ""))
                if p.stderr:
                    log_fp.write("STDERR: " + p.stderr + ("\n" if not p.stderr.endswith("\n") else ""))
                log_fp.flush()
            if p.returncode == 0:
                return p
            last_err = (p.stderr or p.stdout or f"colab failed ({p.returncode})").strip()
        except subprocess.TimeoutExpired as exc:
            last_err = f"colab timed out after {timeout}s ({exc})"
            last_proc = subprocess.CompletedProcess(cmd, 124, stdout="", stderr=last_err)
            if log_fp is not None:
                log_fp.write(f"$ {' '.join(cmd)} (timeout={timeout}s)\n")
                log_fp.flush()

        if attempt < retries and _is_transient_colab_error(last_err):
            if log_fp is not None:
                log_fp.write(f"# retrying transient colab failure ({attempt + 1}/{retries}): {last_err}\n")
                log_fp.flush()
            time.sleep(3)
            continue
        if check:
            raise RuntimeError(last_err)
        return last_proc  # type: ignore[return-value]
    raise RuntimeError(last_err or "colab command failed")


def cmd_gpu_sessions() -> None:
    p_sess = _run_colab(["sessions"], check=False, timeout=20)
    sessions = parse_colab_sessions(p_sess.stdout + "\n" + p_sess.stderr)
    p_use = _run_colab(["usage"], check=False, timeout=20)
    usage = parse_colab_usage(p_use.stdout + "\n" + p_use.stderr)
    res = {
        "sessions": sessions,
        "usage": usage,
        "ok": p_sess.returncode == 0,
        "error": "" if p_sess.returncode == 0 else (p_sess.stderr or p_sess.stdout).strip(),
    }
    sys.stdout.write(json.dumps(res, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def cmd_gpu_stop(session_name: str) -> None:
    name = (session_name or "").strip()
    if not name.startswith("studio-"):
        raise ValueError(f"Refusing to stop non-Studio Colab session: {name!r}")
    _run_colab(["stop", "-s", name], check=True, timeout=30)
    sys.stdout.write(json.dumps({"stopped": name}, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def cmd_gpu_free(session_name: str) -> None:
    name = (session_name or "").strip()
    if not name.startswith("studio-"):
        raise ValueError(f"Refusing to free non-Studio Colab session: {name!r}")
    code = f"""import os, subprocess, time, urllib.request
opener = urllib.request.build_opener(urllib.request.ProxyHandler({{}}))
try:
    req = urllib.request.Request('http://127.0.0.1:8188/free', data=b'{{"unload_models":true,"free_memory":true}}', headers={{'Content-Type':'application/json'}})
    with opener.open(req, timeout=15) as r:
        print('FREE_STATUS', r.status)
except Exception as e:
    print('COMFY_FREE_SKIP', e)
subprocess.run(['pkill', '-f', 'grock_llama_watchdog.py'], check=False)
subprocess.run(['pkill', '-f', 'llama-server.*--port {LLAMA_SERVER_PORT}'], check=False)
deadline = time.time() + 5
while time.time() < deadline:
    try:
        with opener.open('http://127.0.0.1:{LLAMA_SERVER_PORT}/health', timeout=1):
            time.sleep(0.5)
    except Exception:
        break
subprocess.run(['pkill', '-9', '-f', 'llama-server.*--port {LLAMA_SERVER_PORT}'], check=False)
if os.path.exists('/tmp/grock_llama_state.json'):
    os.remove('/tmp/grock_llama_state.json')
"""
    with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as tf:
        tf.write(code)
        tf_path = tf.name
    try:
        _run_colab(["exec", "-s", name, "--timeout", "30", "-f", tf_path], check=True, timeout=45)
    finally:
        if os.path.exists(tf_path):
            os.remove(tf_path)
    sys.stdout.write(json.dumps({"freed": name}, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def cmd_gpu_restart_kernel(session_name: str) -> None:
    name = (session_name or "").strip()
    if not name.startswith("studio-"):
        raise ValueError(f"Refusing to restart kernel on non-Studio Colab session: {name!r}")
    _run_colab(["restart-kernel", "-s", name], check=False, timeout=25)
    sys.stdout.write(json.dumps({"restarted": name}, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def cmd_archive_quark(files: List[str], parent_fid: str = "") -> None:
    valid_files = [f for f in files if os.path.exists(f)]
    if not valid_files:
        raise ValueError("No existing files provided to archive-quark")
    cmd = ["node", QUARK_DRIVE_SCRIPT, "upload"] + valid_files
    fid = (parent_fid or "").strip()
    if fid:
        cmd.extend(["--parent-fid", fid])
    env = strip_proxy_env()
    p = subprocess.run(cmd, env=env, capture_output=True, text=True, timeout=300)
    result = {
        "ok": p.returncode == 0,
        "stdout": p.stdout.strip(),
        "stderr": p.stderr.strip(),
    }
    sys.stdout.write(json.dumps(result, ensure_ascii=False) + "\n")
    sys.stdout.flush()
    if p.returncode != 0:
        sys.exit(1)


def _ensure_studio_session(gpu_type: str, preferred_session: str, log_fp) -> Tuple[str, str]:
    gpu = (gpu_type or "L4").strip().upper()
    p = _run_colab(["sessions"], log_fp=log_fp, check=False, timeout=25)
    sessions = parse_colab_sessions(p.stdout + "\n" + p.stderr)

    if preferred_session:
        for s in sessions:
            if s["name"] == preferred_session and s["studioManaged"] and s["hardware"].upper() == gpu:
                return s["name"], s["hardware"]

    for s in sessions:
        if s["studioManaged"] and s["hardware"].upper() == gpu:
            return s["name"], s["hardware"]

    new_name = f"studio-{gpu.lower()}-{int(time.time()) % 100000}"
    last_err = ""
    seen_503 = False
    for attempt in range(1, 4):
        emit("stage", status="starting_gpu", label=f"分配 Colab {gpu} 显卡 (第 {attempt} 次)…", pct=10)
        attempt_ts = time.time()
        res = _run_colab(
            ["new", "--gpu", gpu, "-s", new_name],
            log_fp=log_fp,
            check=False,
            timeout=180,
        )
        if res.returncode == 0:
            return new_name, gpu
        combined = (res.stderr or "") + "\n" + (res.stdout or "")
        is_412 = (
            ("412" in combined)
            or ("TooManyAssignments" in combined)
            or ("too many" in combined.lower())
            or _colab_log_has_recent_http(attempt_ts, "412")
        )
        if is_412:
            raise RuntimeError("已达 Google Colab 账号并发显卡上限 (HTTP 412)，请先在右上角释放一张空闲显卡后再试")
        is_503 = ("503" in combined) or _colab_log_has_recent_503(attempt_ts)
        if is_503:
            seen_503 = True
            last_err = f"Google Colab {gpu} 集群繁忙/暂时无卡 (HTTP 503)，建议切换 G4 / A100 / T4 卡型或稍后重试"
        else:
            last_err = combined.strip()
        if (is_503 or any(code in combined for code in ("502", "504"))) and attempt < 3:
            if is_503:
                emit("stage", status="starting_gpu", label=f"Colab {gpu} 集群繁忙 (503)，稍后第 {attempt + 1} 次重试…", pct=10)
            time.sleep(20)
            continue
        break
    if seen_503:
        raise RuntimeError(last_err)
    raise RuntimeError(f"无法分配 Colab {gpu} 显卡: {last_err}")


def _build_gdrive_manifest_for_assets(tier2_assets: List[Dict[str, Any]], log_fp) -> Optional[str]:
    if not tier2_assets:
        return None
    env = strip_proxy_env()
    by_dir: Dict[str, List[Dict[str, Any]]] = {}
    for asset in tier2_assets:
        gd_paths = asset.get("gdrive_paths") or []
        if not gd_paths:
            continue
        rel = gd_paths[0]
        parent = os.path.dirname(rel)
        rclone_dir = f"gdrive:comfy_models/{parent}/" if parent else "gdrive:comfy_models/"
        by_dir.setdefault(rclone_dir, []).append(asset)

    merged_token = ""
    merged_files: List[Dict[str, Any]] = []
    for rclone_dir, wanted_list in by_dir.items():
        with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False) as tf:
            tmp_m = tf.name
        try:
            p = subprocess.run(
                ["python3", MINT_GDRIVE_SCRIPT, rclone_dir, tmp_m],
                env=env,
                capture_output=True,
                text=True,
                timeout=60,
            )
            if log_fp is not None:
                log_fp.write(f"$ mint_gdrive_manifest.py {rclone_dir} (rc={p.returncode})\n{p.stdout}\n{p.stderr}\n")
                log_fp.flush()
            if p.returncode != 0:
                raise RuntimeError(f"生成 GDrive 清单失败 ({rclone_dir}): {p.stderr or p.stdout}")
            data = json.load(open(tmp_m, "r", encoding="utf-8"))
            merged_token = data.get("access_token") or merged_token
            files_by_name = {f["name"]: f for f in data.get("files", [])}
            for asset in wanted_list:
                gd_name = os.path.basename(asset["gdrive_paths"][0])
                hit = files_by_name.get(gd_name) or files_by_name.get(asset["filename"])
                if not hit:
                    raise RuntimeError(f"Google Drive 中未找到模型 {gd_name} ({rclone_dir})")
                merged_files.append(
                    {
                        "id": hit["id"],
                        "name": asset["filename"],
                        "size": hit.get("size", 0),
                        "dest": f"/content/ComfyUI/models/{asset['subdir']}/{asset['filename']}",
                    }
                )
        finally:
            if os.path.exists(tmp_m):
                os.remove(tmp_m)

    with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False, encoding="utf-8") as out_f:
        json.dump({"access_token": merged_token, "files": merged_files}, out_f)
        out_path = out_f.name
    os.chmod(out_path, 0o600)
    return out_path


def _generate_remote_bootstrap_script(
    custom_nodes: List[str],
    tier1_assets: List[Dict[str, Any]],
    tier3_assets: List[Dict[str, Any]],
    has_gdrive_manifest: bool,
    has_hf_token: bool,
    unload_before: bool,
    required_node_types: Optional[List[str]] = None,
    min_free_gb: float = 25.0,
) -> str:
    cfg_json = json.dumps(
        {
            "custom_nodes": custom_nodes,
            "tier1_assets": tier1_assets,
            "tier3_assets": [{"filename": x["filename"], "subdir": x["subdir"], "tmp_path": x["tmp_path"]} for x in (tier3_assets or [])],
            "has_gdrive_manifest": has_gdrive_manifest,
            "has_hf_token": has_hf_token,
            "unload_before": unload_before,
            "required_node_types": list(required_node_types or []),
            "min_free_gb": float(min_free_gb),
        },
        ensure_ascii=False,
    )
    return f'''import json
import os
import shutil
import struct
import subprocess
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor

CFG = json.loads({cfg_json!r})
COMFY_DIR = "/content/ComfyUI"
MODELS_DIR = os.path.join(COMFY_DIR, "models")
HF_TOK_PATH = "/tmp/.grock_hf_tok"
GD_MANIFEST_PATH = "/tmp/grock_gdrive_manifest.json"


def run(cmd, check=True):
    p = subprocess.run(cmd, shell=True, text=True)
    if check and p.returncode != 0:
        raise RuntimeError(f"Command failed ({{p.returncode}}): {{cmd}}")
    return p.returncode


def check_st(path, min_bytes=65536):
    if not os.path.exists(path):
        raise RuntimeError(f"Missing model file {{path}}")
    sz = os.path.getsize(path)
    if sz < min_bytes:
        raise RuntimeError(f"Model file too small {{path}}: {{sz}}")
    if path.endswith(".safetensors"):
        with open(path, "rb") as f:
            hl = struct.unpack("<Q", f.read(8))[0]
            if hl <= 0 or hl >= sz:
                raise RuntimeError(f"Invalid safetensors header {{path}}: {{hl}}")
            json.loads(f.read(hl).decode("utf-8"))


def ensure_comfy_and_nodes():
    print("STAGE:syncing_assets", flush=True)
    installed_any = False
    if shutil.which("aria2c") is None:
        run("apt-get -qq update && apt-get -qq install -y aria2", check=False)
    fresh = not os.path.exists(COMFY_DIR)
    if fresh:
        installed_any = True
        run(f"git clone --depth 1 https://github.com/comfyanonymous/ComfyUI.git {{COMFY_DIR}}")
        run(f"python3 -m pip install -q -r {{COMFY_DIR}}/requirements.txt comfy-kitchen")
    cn_root = os.path.join(COMFY_DIR, "custom_nodes")
    os.makedirs(cn_root, exist_ok=True)
    for url in CFG.get("custom_nodes") or []:
        u = url.strip()
        if not u:
            continue
        if u.startswith("hf_dir:"):
            spec_path = u[len("hf_dir:"):].strip("/")
            parts = spec_path.split("/")
            if len(parts) >= 3:
                repo_id = "/".join(parts[:2])
                subdir = "/".join(parts[2:])
                node_name = os.path.basename(subdir)
                dst = os.path.join(cn_root, node_name)
                if not os.path.exists(os.path.join(dst, "nodes.py")):
                    installed_any = True
                    os.makedirs(dst, exist_ok=True)
                    for fname in ("__init__.py", "nodes.py"):
                        raw_url = f"https://huggingface.co/{{repo_id}}/resolve/main/{{subdir}}/{{fname}}"
                        with urllib.request.urlopen(raw_url, timeout=30) as resp:
                            payload_bytes = resp.read()
                        with open(os.path.join(dst, fname), "wb") as nf:
                            nf.write(payload_bytes)
            continue
        repo_name = os.path.basename(u.rstrip("/")).removesuffix(".git")
        dst = os.path.join(cn_root, repo_name)
        if not os.path.exists(dst):
            installed_any = True
            run(f"git clone --depth 1 {{u!r}} {{dst!r}}")
            req = os.path.join(dst, "requirements.txt")
            if os.path.exists(req):
                run(f"python3 -m pip install -q -r {{req!r}}", check=False)
    return installed_any


def aria_run_with_heartbeat(url, dst_dir, dst_name, expected_bytes=0, hf_token=""):
    dst_path = os.path.join(dst_dir, dst_name)
    cmd = [
        "aria2c", "-c", "-x", "8", "-s", "8", "-k", "4M",
        "--file-allocation=none", "--connect-timeout=20", "--timeout=180",
        "--console-log-level=warn", "-d", dst_dir, "-o", dst_name,
    ]
    if hf_token:
        cmd.extend(["--header", f"Authorization: Bearer {{hf_token}}"])
    cmd.append(url)

    err_log = "/tmp/grock_aria_err.log"
    with open(err_log, "w", encoding="utf-8", errors="replace") as ef:
        p = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=ef, text=True)
        start_ts = time.time()
        last_progress_ts = start_ts
        last_emit_ts = start_ts
        last_written = -1
        while p.poll() is None:
            time.sleep(2)
            now = time.time()
            written = 0
            try:
                st = os.stat(dst_path)
                blocks = getattr(st, "st_blocks", 0)
                written = (blocks * 512) if blocks > 0 else st.st_size
            except OSError:
                written = 0
            if written > last_written:
                last_written = written
                last_progress_ts = now
            if (now - last_emit_ts) >= 15.0 and ((now - last_progress_ts) <= 180.0 or (now - start_ts) <= 30.0):
                last_emit_ts = now
                elapsed = max(1.0, now - start_ts)
                speed_mbs = (written / 1048576.0) / elapsed
                done_mb = written / 1048576.0
                total_mb = (expected_bytes / 1048576.0) if expected_bytes > 0 else 0.0
                print(f"DOWNLOAD_PROGRESS:{{dst_name}}:{{done_mb:.0f}}:{{total_mb:.0f}}:{{speed_mbs:.1f}}", flush=True)
    if p.returncode != 0:
        tail = ""
        try:
            tail = open(err_log, "r", encoding="utf-8", errors="replace").read()[-600:].strip()
        except Exception:
            pass
        raise RuntimeError(f"aria2c failed for {{dst_name}} (rc={{p.returncode}}): {{tail}}")


def collect_boot_keep_names():
    keep = set()
    for a in (CFG.get("tier1_assets") or []) + (CFG.get("tier3_assets") or []):
        fn = a.get("filename") or ""
        if fn:
            keep.add(fn)
    if CFG.get("has_gdrive_manifest") and os.path.exists(GD_MANIFEST_PATH):
        try:
            manifest = json.load(open(GD_MANIFEST_PATH, "r", encoding="utf-8"))
            for item in manifest.get("files") or []:
                nm = item.get("name") or ""
                if nm:
                    keep.add(nm)
        except Exception:
            pass
    return keep


def ensure_disk_space(keep_names, min_free_gb=25.0):
    scan_roots = [MODELS_DIR, "/content/studio_models", "/content/vlm_models"]
    for root in scan_roots:
        if not os.path.exists(root):
            continue
        for dirpath, _dn, fns in os.walk(root):
            for fn in fns:
                if fn.endswith(".part") or fn.endswith(".aria2"):
                    stem = fn[:-5] if fn.endswith(".part") else fn[:-6]
                    if stem not in keep_names:
                        try:
                            os.remove(os.path.join(dirpath, fn))
                        except OSError:
                            pass

    target_bytes = int(min_free_gb * 1024 * 1024 * 1024)
    try:
        free_now = shutil.disk_usage("/content").free
    except OSError:
        return
    if free_now >= target_bytes:
        return

    cands = []
    exts = (".safetensors", ".gguf", ".ckpt", ".pt", ".pth", ".bin")
    for root in scan_roots:
        if not os.path.exists(root):
            continue
        for dirpath, _dn, fns in os.walk(root):
            for fn in fns:
                if not fn.lower().endswith(exts) or fn in keep_names:
                    continue
                fp = os.path.join(dirpath, fn)
                try:
                    st = os.stat(fp)
                    cands.append((st.st_mtime, st.st_size, fp))
                except OSError:
                    pass
    cands.sort(key=lambda x: x[0])
    freed = 0
    for _mt, sz, fp in cands:
        try:
            os.remove(fp)
            if os.path.exists(fp + ".aria2"):
                os.remove(fp + ".aria2")
            freed += sz
        except OSError:
            continue
        try:
            if shutil.disk_usage("/content").free >= target_bytes:
                break
        except OSError:
            break
    if freed > 0:
        print(f"STAGE:pruning_disk:{{freed / (1024**3):.1f}}GB", flush=True)


def try_crosslink(dst, subdir, filename):
    alt = os.path.join("/content/studio_models", subdir, filename)
    if not os.path.exists(alt):
        return False
    try:
        check_st(alt)
    except Exception:
        return False
    os.makedirs(os.path.dirname(dst), exist_ok=True)
    if os.path.lexists(dst):
        os.remove(dst)
    try:
        os.link(alt, dst)
    except OSError:
        os.symlink(alt, dst)
    return True


def download_tier1():
    hf_token = ""
    if CFG.get("has_hf_token") and os.path.exists(HF_TOK_PATH):
        with open(HF_TOK_PATH, "r", encoding="utf-8") as f:
            hf_token = f.read().strip()
    try:
        for item in CFG.get("tier1_assets") or []:
            dst = os.path.join(MODELS_DIR, item["subdir"], item["filename"])
            os.makedirs(os.path.dirname(dst), exist_ok=True)
            if os.path.exists(dst) and os.path.getsize(dst) >= 65536:
                try:
                    check_st(dst)
                    continue
                except Exception:
                    os.remove(dst)
            if try_crosslink(dst, item["subdir"], item["filename"]):
                continue
            url = item["url"]
            print(f"DOWNLOAD_T1:{{item['filename']}}", flush=True)
            aria_run_with_heartbeat(
                url,
                os.path.dirname(dst),
                os.path.basename(dst),
                expected_bytes=int(item.get("size_bytes") or 0),
                hf_token=hf_token if item.get("requires_hf_token") else "",
            )
            check_st(dst)
    finally:
        if os.path.exists(HF_TOK_PATH):
            os.remove(HF_TOK_PATH)


def download_tier2():
    if not CFG.get("has_gdrive_manifest") or not os.path.exists(GD_MANIFEST_PATH):
        return
    try:
        with open(GD_MANIFEST_PATH, "r", encoding="utf-8") as f:
            manifest = json.load(f)
        tok = manifest["access_token"]
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({{}}))

        def fetch_one(item):
            dst = item["dest"]
            os.makedirs(os.path.dirname(dst), exist_ok=True)
            if os.path.exists(dst) and os.path.getsize(dst) >= 65536:
                try:
                    check_st(dst)
                    return
                except Exception:
                    os.remove(dst)
            rel_parts = os.path.relpath(dst, MODELS_DIR).split(os.sep, 1)
            if len(rel_parts) == 2 and try_crosslink(dst, rel_parts[0], rel_parts[1]):
                return
            print(f"DOWNLOAD_T2:{{item['name']}}", flush=True)
            url = f"https://www.googleapis.com/drive/v3/files/{{item['id']}}?alt=media"
            req = urllib.request.Request(url, headers={{"Authorization": f"Bearer {{tok}}"}})
            tmp_dst = dst + ".part"
            total_bytes = int(item.get("size") or 0)
            start_ts = time.time()
            last_emit_ts = start_ts
            done_bytes = 0
            with opener.open(req, timeout=300) as resp, open(tmp_dst, "wb") as out:
                if total_bytes <= 0:
                    try:
                        total_bytes = int(resp.headers.get("Content-Length") or 0)
                    except Exception:
                        total_bytes = 0
                while True:
                    chunk = resp.read(4 * 1024 * 1024)
                    if not chunk:
                        break
                    out.write(chunk)
                    done_bytes += len(chunk)
                    now = time.time()
                    if (now - last_emit_ts) >= 12.0:
                        last_emit_ts = now
                        speed_mbs = (done_bytes / 1048576.0) / max(1.0, now - start_ts)
                        print(f"DOWNLOAD_PROGRESS:{{item['name']}}:{{done_bytes / 1048576:.0f}}:{{total_bytes / 1048576:.0f}}:{{speed_mbs:.1f}}", flush=True)
            os.replace(tmp_dst, dst)
            check_st(dst)

        with ThreadPoolExecutor(max_workers=4) as pool:
            list(pool.map(fetch_one, manifest.get("files") or []))
    finally:
        if os.path.exists(GD_MANIFEST_PATH):
            os.remove(GD_MANIFEST_PATH)


def place_and_verify_tier3():
    for item in CFG.get("tier3_assets") or []:
        src = item["tmp_path"]
        dst = os.path.join(MODELS_DIR, item["subdir"], item["filename"])
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        if os.path.exists(src):
            shutil.move(src, dst)
        check_st(dst)


def missing_required_nodes():
    req_types = CFG.get("required_node_types") or []
    if not req_types:
        return []
    try:
        with urllib.request.urlopen("http://127.0.0.1:8188/object_info", timeout=15) as r:
            oi = json.loads(r.read().decode("utf-8"))
        return [nt for nt in req_types if nt not in oi]
    except Exception:
        return []


def stop_comfy_server(is_up_fn):
    run('pkill -f "main[.]py.*--port 8188"', check=False)
    run('pkill -f "/content/ComfyUI/main.py"', check=False)
    deadline = time.time() + 10
    while time.time() < deadline:
        if not is_up_fn():
            return
        time.sleep(0.5)
    run('pkill -9 -f "main[.]py.*--port 8188"', check=False)
    run('pkill -9 -f "/content/ComfyUI/main.py"', check=False)
    deadline2 = time.time() + 5
    while time.time() < deadline2:
        if not is_up_fn():
            return
        time.sleep(0.5)


def ensure_comfy_server(installed_new_nodes=False):
    print("STAGE:starting_comfy", flush=True)
    def is_up():
        try:
            with urllib.request.urlopen("http://127.0.0.1:8188/system_stats", timeout=2) as r:
                return r.status == 200
        except Exception:
            return False

    restarted = False
    if is_up():
        missing = missing_required_nodes()
        if installed_new_nodes or missing:
            print("STAGE:restarting_comfy", flush=True)
            stop_comfy_server(is_up)
            restarted = True

    if not is_up():
        logf = open("/content/comfyui.log", "a", encoding="utf-8")
        subprocess.Popen(
            ["python3", "main.py", "--listen", "127.0.0.1", "--port", "8188"],
            cwd=COMFY_DIR,
            stdin=subprocess.DEVNULL,
            stdout=logf,
            stderr=subprocess.STDOUT,
            start_new_session=True,
            close_fds=True,
        )
        restarted = True
        deadline = time.time() + 180
        while time.time() < deadline:
            if is_up():
                break
            time.sleep(2)
        if not is_up():
            tail = ""
            if os.path.exists("/content/comfyui.log"):
                tail = open("/content/comfyui.log").read()[-1200:]
            raise RuntimeError("ComfyUI failed to start: " + tail)

    still_missing = missing_required_nodes()
    if still_missing:
        diag = ""
        if os.path.exists("/content/comfyui.log"):
            raw_log = open("/content/comfyui.log", errors="replace").read()
            hits = [
                ln for ln in raw_log.splitlines()
                if any(tok in ln for tok in ("IMPORT FAILED", "Traceback", "ModuleNotFoundError", "Error"))
                or any(nt in ln for nt in still_missing)
            ]
            diag = "\\n".join(hits[-20:]) if hits else raw_log[-1500:]
        raise RuntimeError(f"ComfyUI 缺少必需节点 {{still_missing}}，插件加载日志:\\n{{diag}}")

    if CFG.get("unload_before") and not restarted:
        req = urllib.request.Request(
            "http://127.0.0.1:8188/free",
            data=b'{{"unload_models":true,"free_memory":true}}',
            headers={{"Content-Type": "application/json"}},
        )
        try:
            urllib.request.urlopen(req, timeout=15).read()
            time.sleep(1.5)
        except Exception:
            pass
    print("BOOTSTRAP_OK", flush=True)


def stop_llama_server():
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({{}}))
    def llama_up():
        try:
            with opener.open("http://127.0.0.1:{LLAMA_SERVER_PORT}/health", timeout=1) as r:
                return r.status == 200
        except Exception:
            return False

    if not llama_up() and not os.path.exists("/tmp/grock_llama_state.json"):
        return
    print("STAGE:stopping_vlm", flush=True)
    run('pkill -f "grock_llama_watchdog.py"', check=False)
    run('pkill -f "llama-server.*--port {LLAMA_SERVER_PORT}"', check=False)
    deadline = time.time() + 8
    while time.time() < deadline:
        if not llama_up():
            break
        time.sleep(0.5)
    if llama_up():
        run('pkill -9 -f "llama-server.*--port {LLAMA_SERVER_PORT}"', check=False)
        deadline2 = time.time() + 4
        while time.time() < deadline2 and llama_up():
            time.sleep(0.5)
    if os.path.exists("/tmp/grock_llama_state.json"):
        os.remove("/tmp/grock_llama_state.json")


installed_new_nodes = ensure_comfy_and_nodes()
stop_llama_server()
ensure_disk_space(collect_boot_keep_names(), min_free_gb=float(CFG.get("min_free_gb") or 25.0))
download_tier1()
download_tier2()
place_and_verify_tier3()
ensure_comfy_server(installed_new_nodes=installed_new_nodes)
'''


def _format_download_progress_label(line: str) -> Optional[str]:
    parts = line.split(":", 4)
    if len(parts) < 5:
        return None
    name = parts[1]
    try:
        done_mb = float(parts[2])
        total_mb = float(parts[3])
    except ValueError:
        return None
    speed = parts[4].strip() or "0.0"
    if total_mb >= 1024.0:
        sz = f"{done_mb / 1024.0:.1f}/{total_mb / 1024.0:.1f} GB"
    elif total_mb > 0.0:
        sz = f"{done_mb:.0f}/{total_mb:.0f} MB"
    else:
        sz = f"{done_mb:.0f} MB"
    return f"拉取 {name} ({sz} · {speed} MB/s)…"


def _generate_remote_tela_bootstrap_script(
    tier1_assets: List[Dict[str, Any]],
    tier3_assets: List[Dict[str, Any]],
    has_gdrive_manifest: bool,
    has_hf_token: bool,
    min_free_gb: float = 25.0,
    allow_fallback: bool = True,
) -> str:
    cfg_json = json.dumps(
        {
            "tier1_assets": tier1_assets,
            "tier3_assets": [{"filename": x["filename"], "subdir": x["subdir"], "tmp_path": x["tmp_path"]} for x in (tier3_assets or [])],
            "has_gdrive_manifest": has_gdrive_manifest,
            "has_hf_token": has_hf_token,
            "min_free_gb": float(min_free_gb),
            "allow_fallback": bool(allow_fallback),
            "install_url": TELA_INSTALL_URL,
            "llama_port": LLAMA_SERVER_PORT,
        },
        ensure_ascii=False,
    )
    return f'''import json
import os
import shutil
import struct
import subprocess
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor

CFG = json.loads({cfg_json!r})
MODELS_DIR = {TELA_MODELS_DIR!r}
COMFY_MODELS_DIR = "/content/ComfyUI/models"
INPUT_DIR = "/content/studio_input"
OUTPUT_DIR = "/content/studio_output"
HF_TOK_PATH = "/tmp/.grock_hf_tok"
GD_MANIFEST_PATH = "/tmp/grock_gdrive_manifest.json"
TELA_BIN = os.path.expanduser("~/.local/bin/tela")


def run(cmd, check=True):
    p = subprocess.run(cmd, shell=True, capture_output=True, text=True)
    if check and p.returncode != 0:
        raise RuntimeError(f"Command failed ({{p.returncode}}): {{cmd}}\\n{{(p.stderr or p.stdout or '')[-800:]}}")
    return p


def check_st(path, min_bytes=65536):
    if not os.path.exists(path):
        raise RuntimeError(f"Missing model file {{path}}")
    sz = os.path.getsize(path)
    if sz < min_bytes:
        raise RuntimeError(f"Model file too small {{path}}: {{sz}}")
    if path.endswith(".safetensors"):
        with open(path, "rb") as f:
            hl = struct.unpack("<Q", f.read(8))[0]
            if hl <= 0 or hl >= sz:
                raise RuntimeError(f"Invalid safetensors header {{path}}: {{hl}}")
            json.loads(f.read(hl).decode("utf-8"))


def free_comfy_and_vlm():
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({{}}))
    try:
        req = urllib.request.Request(
            "http://127.0.0.1:8188/free",
            data=b'{{"unload_models":true,"free_memory":true}}',
            headers={{"Content-Type": "application/json"}},
        )
        with opener.open(req, timeout=8) as r:
            r.read()
    except Exception:
        pass

    llama_port = int(CFG.get("llama_port") or 8189)
    def llama_up():
        try:
            with opener.open(f"http://127.0.0.1:{{llama_port}}/health", timeout=1) as r:
                return r.status == 200
        except Exception:
            return False

    if llama_up() or os.path.exists("/tmp/grock_llama_state.json"):
        print("STAGE:stopping_vlm", flush=True)
        run('pkill -f "grock_llama_watchdog.py"', check=False)
        run(f'pkill -f "llama-server.*--port {{llama_port}}"', check=False)
        deadline = time.time() + 6
        while time.time() < deadline and llama_up():
            time.sleep(0.5)
        if llama_up():
            run(f'pkill -9 -f "llama-server.*--port {{llama_port}}"', check=False)
        if os.path.exists("/tmp/grock_llama_state.json"):
            os.remove("/tmp/grock_llama_state.json")


def ensure_tools_and_dirs():
    for sub in ("diffusion_models", "text_encoders", "vae", "loras", "latent_upscale_models"):
        os.makedirs(os.path.join(MODELS_DIR, sub), exist_ok=True)
    os.makedirs(INPUT_DIR, exist_ok=True)
    os.makedirs(OUTPUT_DIR, exist_ok=True)
    if shutil.which("aria2c") is None or shutil.which("ffmpeg") is None or shutil.which("ffprobe") is None:
        run("apt-get -qq update && apt-get -qq install -y aria2 ffmpeg", check=False)


def ensure_and_verify_tela():
    print("STAGE:installing_tela", flush=True)
    if not os.path.exists(TELA_BIN):
        url = CFG.get("install_url") or "https://raw.githubusercontent.com/sfumato-ai/tela/main/install.sh"
        p_inst = run(f"curl -fsSL {{url!r}} | sh", check=False)
        if p_inst.returncode != 0 or not os.path.exists(TELA_BIN):
            msg = (p_inst.stderr or p_inst.stdout or "install.sh failed").strip()[-400:]
            raise RuntimeError(f"Tela install failed: {{msg}}")

    p_ldd = run(f"ldd {{TELA_BIN!r}}", check=False)
    ldd_missing = [ln.strip() for ln in (p_ldd.stdout or "").splitlines() if "not found" in ln]
    if ldd_missing:
        raise RuntimeError("Missing shared libraries: " + "; ".join(ldd_missing[:4]))

    p_ver = run(f"{{TELA_BIN!r}} --version", check=False)
    if p_ver.returncode != 0:
        msg = (p_ver.stderr or p_ver.stdout or "tela --version failed").strip()[-300:]
        raise RuntimeError(msg)
    ver_str = (p_ver.stdout or p_ver.stderr or "tela").strip().splitlines()[0]

    p_doc = run(f"{{TELA_BIN!r}} doctor --json --models {{MODELS_DIR!r}}", check=False)
    doc_raw = (p_doc.stdout or "").strip()
    doc_err = (p_doc.stderr or "").strip()
    doc_obj = None
    for candidate in ([doc_raw] + doc_raw.splitlines()):
        c = candidate.strip()
        if c.startswith("{{") and c.endswith("}}"):
            try:
                doc_obj = json.loads(c)
                break
            except Exception:
                pass
    if isinstance(doc_obj, dict):
        gpu_obj = doc_obj.get("gpu") or {{}}
        if isinstance(gpu_obj, dict):
            support_val = str(gpu_obj.get("support") or "").lower()
            if (gpu_obj.get("ok") is False) or (gpu_obj.get("kernel_image_ok") is False) or support_val == "unsupported":
                err_msg = gpu_obj.get("kernel_image_error") or f"GPU unsupported ({{gpu_obj.get('name')}} {{gpu_obj.get('cc')}} {{gpu_obj.get('support')}})"
                raise RuntimeError(err_msg)
        media_obj = doc_obj.get("media") or {{}}
        if isinstance(media_obj, dict) and ((media_obj.get("ffmpeg") is False) or (media_obj.get("ffprobe") is False)):
            raise RuntimeError("ffmpeg/ffprobe unavailable for Tela")
        cache_obj = doc_obj.get("cache") or {{}}
        if isinstance(cache_obj, dict) and cache_obj.get("writable") is False:
            raise RuntimeError("Tela cache dir not writable")
    elif p_doc.returncode != 0:
        low_doc = (doc_raw + "\\n" + doc_err).lower()
        only_models_missing = ("models" in low_doc and "supported" in low_doc and "not supported" not in low_doc and "unsupported" not in low_doc)
        if not only_models_missing:
            raise RuntimeError((doc_err or doc_raw or f"tela doctor exited {{p_doc.returncode}}")[-400:])

    print(f"TELA_DOCTOR_OK:{{ver_str}}", flush=True)


def aria_run_with_heartbeat(url, dst_dir, dst_name, expected_bytes=0, hf_token=""):
    dst_path = os.path.join(dst_dir, dst_name)
    cmd = [
        "aria2c", "-c", "-x", "8", "-s", "8", "-k", "4M",
        "--file-allocation=none", "--connect-timeout=20", "--timeout=180",
        "--console-log-level=warn", "-d", dst_dir, "-o", dst_name,
    ]
    if hf_token:
        cmd.extend(["--header", f"Authorization: Bearer {{hf_token}}"])
    cmd.append(url)
    err_log = "/tmp/grock_aria_err.log"
    with open(err_log, "w", encoding="utf-8", errors="replace") as ef:
        p = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=ef, text=True)
        start_ts = time.time()
        last_progress_ts = start_ts
        last_emit_ts = start_ts
        last_written = -1
        while p.poll() is None:
            time.sleep(2)
            now = time.time()
            try:
                st = os.stat(dst_path)
                blocks = getattr(st, "st_blocks", 0)
                written = (blocks * 512) if blocks > 0 else st.st_size
            except OSError:
                written = 0
            if written > last_written:
                last_written = written
                last_progress_ts = now
            if (now - last_emit_ts) >= 15.0 and ((now - last_progress_ts) <= 180.0 or (now - start_ts) <= 30.0):
                last_emit_ts = now
                elapsed = max(1.0, now - start_ts)
                speed_mbs = (written / 1048576.0) / elapsed
                done_mb = written / 1048576.0
                total_mb = (expected_bytes / 1048576.0) if expected_bytes > 0 else 0.0
                print(f"DOWNLOAD_PROGRESS:{{dst_name}}:{{done_mb:.0f}}:{{total_mb:.0f}}:{{speed_mbs:.1f}}", flush=True)
    if p.returncode != 0:
        tail = ""
        try:
            tail = open(err_log, "r", encoding="utf-8", errors="replace").read()[-600:].strip()
        except Exception:
            pass
        raise RuntimeError(f"aria2c failed for {{dst_name}} (rc={{p.returncode}}): {{tail}}")


def collect_boot_keep_names():
    keep = set()
    for a in (CFG.get("tier1_assets") or []) + (CFG.get("tier3_assets") or []):
        fn = a.get("filename") or ""
        if fn:
            keep.add(fn)
    if CFG.get("has_gdrive_manifest") and os.path.exists(GD_MANIFEST_PATH):
        try:
            manifest = json.load(open(GD_MANIFEST_PATH, "r", encoding="utf-8"))
            for item in manifest.get("files") or []:
                nm = item.get("name") or ""
                if nm:
                    keep.add(nm)
        except Exception:
            pass
    return keep


def ensure_disk_space(keep_names, min_free_gb=25.0):
    scan_roots = [MODELS_DIR, COMFY_MODELS_DIR, "/content/vlm_models"]
    for root in scan_roots:
        if not os.path.exists(root):
            continue
        for dirpath, _dn, fns in os.walk(root):
            for fn in fns:
                if fn.endswith(".part") or fn.endswith(".aria2"):
                    stem = fn[:-5] if fn.endswith(".part") else fn[:-6]
                    if stem not in keep_names:
                        try:
                            os.remove(os.path.join(dirpath, fn))
                        except OSError:
                            pass
    target_bytes = int(min_free_gb * 1024 * 1024 * 1024)
    try:
        free_now = shutil.disk_usage("/content").free
    except OSError:
        return
    if free_now >= target_bytes:
        return
    cands = []
    exts = (".safetensors", ".gguf", ".ckpt", ".pt", ".pth", ".bin")
    for root in scan_roots:
        if not os.path.exists(root):
            continue
        for dirpath, _dn, fns in os.walk(root):
            for fn in fns:
                if not fn.lower().endswith(exts) or fn in keep_names:
                    continue
                fp = os.path.join(dirpath, fn)
                try:
                    st = os.stat(fp)
                    cands.append((st.st_mtime, st.st_size, fp))
                except OSError:
                    pass
    cands.sort(key=lambda x: x[0])
    freed = 0
    for _mt, sz, fp in cands:
        try:
            os.remove(fp)
            if os.path.exists(fp + ".aria2"):
                os.remove(fp + ".aria2")
            freed += sz
        except OSError:
            continue
        try:
            if shutil.disk_usage("/content").free >= target_bytes:
                break
        except OSError:
            break
    if freed > 0:
        print(f"STAGE:pruning_disk:{{freed / (1024**3):.1f}}GB", flush=True)


def try_crosslink(dst, subdir, filename):
    alt = os.path.join(COMFY_MODELS_DIR, subdir, filename)
    if not os.path.exists(alt):
        return False
    try:
        check_st(alt)
    except Exception:
        return False
    os.makedirs(os.path.dirname(dst), exist_ok=True)
    if os.path.lexists(dst):
        os.remove(dst)
    try:
        os.link(alt, dst)
    except OSError:
        os.symlink(alt, dst)
    return True


def download_tier1():
    hf_token = ""
    if CFG.get("has_hf_token") and os.path.exists(HF_TOK_PATH):
        with open(HF_TOK_PATH, "r", encoding="utf-8") as f:
            hf_token = f.read().strip()
    try:
        for item in CFG.get("tier1_assets") or []:
            dst = os.path.join(MODELS_DIR, item["subdir"], item["filename"])
            os.makedirs(os.path.dirname(dst), exist_ok=True)
            if os.path.exists(dst) and os.path.getsize(dst) >= 65536:
                try:
                    check_st(dst)
                    continue
                except Exception:
                    os.remove(dst)
            if try_crosslink(dst, item["subdir"], item["filename"]):
                continue
            print(f"DOWNLOAD_T1:{{item['filename']}}", flush=True)
            aria_run_with_heartbeat(
                item["url"],
                os.path.dirname(dst),
                os.path.basename(dst),
                expected_bytes=int(item.get("size_bytes") or 0),
                hf_token=hf_token if item.get("requires_hf_token") else "",
            )
            check_st(dst)
    finally:
        if os.path.exists(HF_TOK_PATH):
            os.remove(HF_TOK_PATH)


def download_tier2():
    if not CFG.get("has_gdrive_manifest") or not os.path.exists(GD_MANIFEST_PATH):
        return
    try:
        with open(GD_MANIFEST_PATH, "r", encoding="utf-8") as f:
            manifest = json.load(f)
        tok = manifest["access_token"]
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({{}}))

        def fetch_one(item):
            rel = str(item.get("rel") or "")
            dst = os.path.join(MODELS_DIR, rel) if rel else item["dest"].replace(COMFY_MODELS_DIR, MODELS_DIR, 1)
            os.makedirs(os.path.dirname(dst), exist_ok=True)
            if os.path.exists(dst) and os.path.getsize(dst) >= 65536:
                try:
                    check_st(dst)
                    return
                except Exception:
                    os.remove(dst)
            rel_parts = os.path.relpath(dst, MODELS_DIR).split(os.sep, 1)
            if len(rel_parts) == 2 and try_crosslink(dst, rel_parts[0], rel_parts[1]):
                return
            print(f"DOWNLOAD_T2:{{item['name']}}", flush=True)
            url = f"https://www.googleapis.com/drive/v3/files/{{item['id']}}?alt=media"
            req = urllib.request.Request(url, headers={{"Authorization": f"Bearer {{tok}}"}})
            tmp_dst = dst + ".part"
            total_bytes = int(item.get("size") or 0)
            start_ts = time.time()
            last_emit_ts = start_ts
            done_bytes = 0
            with opener.open(req, timeout=300) as resp, open(tmp_dst, "wb") as out:
                if total_bytes <= 0:
                    try:
                        total_bytes = int(resp.headers.get("Content-Length") or 0)
                    except Exception:
                        total_bytes = 0
                while True:
                    chunk = resp.read(4 * 1024 * 1024)
                    if not chunk:
                        break
                    out.write(chunk)
                    done_bytes += len(chunk)
                    now = time.time()
                    if (now - last_emit_ts) >= 12.0:
                        last_emit_ts = now
                        speed_mbs = (done_bytes / 1048576.0) / max(1.0, now - start_ts)
                        print(f"DOWNLOAD_PROGRESS:{{item['name']}}:{{done_bytes / 1048576:.0f}}:{{total_bytes / 1048576:.0f}}:{{speed_mbs:.1f}}", flush=True)
            os.replace(tmp_dst, dst)
            check_st(dst)

        with ThreadPoolExecutor(max_workers=4) as pool:
            list(pool.map(fetch_one, manifest.get("files") or []))
    finally:
        if os.path.exists(GD_MANIFEST_PATH):
            os.remove(GD_MANIFEST_PATH)


def place_and_verify_tier3():
    for item in CFG.get("tier3_assets") or []:
        src = item["tmp_path"]
        dst = os.path.join(MODELS_DIR, item["subdir"], item["filename"])
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        if os.path.exists(src):
            shutil.move(src, dst)
        check_st(dst)


free_comfy_and_vlm()
ensure_tools_and_dirs()
try:
    ensure_and_verify_tela()
except Exception as exc:
    msg = str(exc).replace("\\n", " ")[:400]
    print(f"TELA_DOCTOR_FAIL:{{msg}}", flush=True)
    if CFG.get("allow_fallback"):
        raise SystemExit(0)
    raise RuntimeError(f"Tela 运行环境自检失败: {{msg}}")

print("STAGE:syncing_assets", flush=True)
ensure_disk_space(collect_boot_keep_names(), min_free_gb=float(CFG.get("min_free_gb") or 25.0))
download_tier1()
download_tier2()
place_and_verify_tier3()
print("BOOTSTRAP_OK", flush=True)
'''


def _generate_remote_tela_render_script(cmd: List[str], out_path: str, max_wait_sec: int = 900) -> str:
    cfg_json = json.dumps({"cmd": list(cmd), "out_path": out_path, "max_wait_sec": int(max_wait_sec)}, ensure_ascii=False)
    return f'''import json
import os
import re
import select
import subprocess
import time

CFG = json.loads({cfg_json!r})
CMD = list(CFG["cmd"])
CMD[0] = os.path.expanduser(CMD[0])
OUT_PATH = CFG["out_path"]
MAX_WAIT = int(CFG.get("max_wait_sec") or 900)

os.makedirs(os.path.dirname(OUT_PATH), exist_ok=True)
if os.path.exists(OUT_PATH):
    os.remove(OUT_PATH)

env = dict(os.environ)
env["TELA_OVERWRITE"] = "1"
env["NO_COLOR"] = "1"

step_pat = re.compile(r"(?:step|Step)\\s*(\\d+)\\s*/\\s*(\\d+)|\\[(\\d+)/(\\d+)\\]")
t0 = time.time()
last_hb = t0
tail = []

proc = subprocess.Popen(
    CMD,
    stdout=subprocess.PIPE,
    stderr=subprocess.STDOUT,
    text=True,
    bufsize=1,
    env=env,
)
assert proc.stdout is not None
fd = proc.stdout.fileno()
buf = ""
while True:
    now = time.time()
    if (now - t0) >= MAX_WAIT:
        proc.kill()
        raise TimeoutError(f"Tela render timed out after {{MAX_WAIT}}s")
    rlist, _, _ = select.select([fd], [], [], 2.0)
    if rlist:
        chunk = os.read(fd, 4096).decode("utf-8", errors="replace")
        if not chunk and proc.poll() is not None:
            break
        buf += chunk.replace("\\r", "\\n")
        while "\\n" in buf:
            line, buf = buf.split("\\n", 1)
            s = line.strip()
            if not s:
                continue
            tail.append(s)
            if len(tail) > 30:
                tail.pop(0)
            m = step_pat.search(s)
            if m:
                cur = m.group(1) or m.group(3)
                tot = m.group(2) or m.group(4)
                print(f"TELA_STEP:{{cur}}:{{tot}}", flush=True)
    elif proc.poll() is not None:
        break
    now2 = time.time()
    if (now2 - last_hb) >= 15.0:
        last_hb = now2
        print(f"PROMPT_HEARTBEAT:{{int(now2 - t0)}}", flush=True)

if buf.strip():
    tail.append(buf.strip())
    if len(tail) > 30:
        tail.pop(0)

rc = proc.wait(timeout=10)
if rc != 0:
    raise RuntimeError(f"Tela render failed (rc={{rc}}):\\n" + "\\n".join(tail[-25:]))
if not os.path.exists(OUT_PATH) or os.path.getsize(OUT_PATH) <= 0:
    raise RuntimeError("Tela render finished without non-empty output file: " + OUT_PATH)

print(f"OUTPUT_FILE:{{os.path.basename(OUT_PATH)}}", flush=True)
'''


def _generate_remote_prompt_script(prompt_dict: Dict[str, Any], total_steps: int, max_wait_sec: int = 900) -> str:
    payload_json = json.dumps({"prompt": prompt_dict, "client_id": "grock_studio"}, ensure_ascii=False)
    return f'''import json
import os
import time
import urllib.error
import urllib.request

COMFY = "http://127.0.0.1:8188"
PAYLOAD = {payload_json!r}.encode("utf-8")
TOTAL_STEPS = {int(total_steps)}

req = urllib.request.Request(f"{{COMFY}}/prompt", data=PAYLOAD, headers={{"Content-Type": "application/json"}})
try:
    with urllib.request.urlopen(req, timeout=30) as r:
        res = json.loads(r.read().decode("utf-8"))
except urllib.error.HTTPError as e:
    body = e.read().decode("utf-8", errors="replace")
    raise RuntimeError(f"ComfyUI /prompt HTTP {{e.code}}: {{body}}")

pid = res["prompt_id"]
print(f"PROMPT_ID:{{pid}}", flush=True)

t0 = time.time()
last_hb = t0
hist = None
while time.time() - t0 < {int(max_wait_sec)}:
    with urllib.request.urlopen(f"{{COMFY}}/history/{{pid}}", timeout=15) as r:
        h = json.loads(r.read().decode("utf-8"))
    if pid in h:
        hist = h[pid]
        break
    now_ts = time.time()
    if (now_ts - last_hb) >= 25.0:
        last_hb = now_ts
        print(f"PROMPT_HEARTBEAT:{{int(now_ts - t0)}}", flush=True)
    time.sleep(0.5 if (now_ts - t0) < 30.0 else 1.5)

if hist is None:
    raise TimeoutError(f"Timeout waiting for ComfyUI prompt {{pid}}")

st = hist.get("status") or {{}}
if st.get("status_str") != "success":
    raise RuntimeError("ComfyUI execution failed: " + json.dumps(st, ensure_ascii=False))

outputs = hist.get("outputs") or {{}}
saved = []
seen = set()
for _node_id, node_out in outputs.items():
    for key in ("videos", "gifs", "audio", "images"):
        for im in node_out.get(key) or []:
            if not isinstance(im, dict):
                continue
            otype = im.get("type")
            if otype not in (None, "", "output"):
                continue
            fn = im.get("filename")
            if not fn:
                continue
            sub = im.get("subfolder") or ""
            rel = os.path.join(sub, fn) if sub else fn
            if rel not in seen:
                seen.add(rel)
                saved.append(rel)

if not saved:
    raise RuntimeError("ComfyUI finished without output files")

for rel in saved:
    print(f"OUTPUT_FILE:{{rel}}", flush=True)
'''


def _run_colab_exec_once(
    cmd: List[str],
    log_fp,
    on_line=None,
    overall_timeout: int = 600,
    idle_timeout: int = 240,
    env: Optional[Dict[str, str]] = None,
) -> List[str]:
    proc = subprocess.Popen(
        cmd,
        env=env if env is not None else strip_proxy_env(),
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=False,
        start_new_session=True,
    )
    lines: List[str] = []
    assert proc.stdout is not None
    fd = proc.stdout.fileno()
    buf = b""
    started_at = time.monotonic()
    last_output_at = started_at
    fatal_deadline: Optional[float] = None
    traceback_since: Optional[float] = None
    watchdog_reason = ""

    def handle_line(raw_bytes: bytes) -> None:
        nonlocal fatal_deadline, traceback_since
        line = raw_bytes.decode("utf-8", errors="replace").rstrip("\r\n")
        lines.append(line)
        if log_fp is not None:
            log_fp.write(line + "\n")
            log_fp.flush()
        if on_line is not None:
            on_line(line)
        low = line.lower()
        if (
            "runtimeerror: connection was lost" in low
            or "session not found" in low
            or "execution timed out" in low
        ):
            if fatal_deadline is None:
                fatal_deadline = time.monotonic() + 3.0
        if "traceback (most recent call last)" in low:
            traceback_since = time.monotonic()

    try:
        while True:
            rlist, _, _ = select.select([fd], [], [], 1.0)
            now = time.monotonic()
            if fd in rlist:
                chunk = os.read(fd, 4096)
                if not chunk:
                    if buf:
                        handle_line(buf)
                        buf = b""
                    break
                last_output_at = now
                data = buf + chunk
                parts = data.split(b"\n")
                buf = parts[-1]
                for part in parts[:-1]:
                    handle_line(part)
                now = time.monotonic()

            if fatal_deadline is not None and now >= fatal_deadline:
                watchdog_reason = "Colab 连接中断（自动结束僵死进程）"
                _kill_proc_group(proc)
                break
            if traceback_since is not None and (now - last_output_at) >= 8.0:
                watchdog_reason = "Colab 异常后进程未退出（自动结束僵死进程）"
                _kill_proc_group(proc)
                break
            if overall_timeout > 0 and (now - started_at) >= overall_timeout:
                watchdog_reason = f"Colab 单次执行超时 ({overall_timeout}s)"
                _kill_proc_group(proc)
                break
            if idle_timeout > 0 and (now - last_output_at) >= idle_timeout:
                watchdog_reason = f"Colab 长时间无输出响应 ({idle_timeout}s)"
                _kill_proc_group(proc)
                break
            if proc.poll() is not None and not rlist:
                # Drain any remaining bytes on closed process before exiting loop
                r2, _, _ = select.select([fd], [], [], 0.05)
                if not r2:
                    if buf:
                        handle_line(buf)
                        buf = b""
                    break
    finally:
        try:
            proc.stdout.close()
        except Exception:
            pass
        _kill_proc_group(proc)

    try:
        rc = proc.wait(timeout=5)
    except Exception:
        _kill_proc_group(proc)
        rc = -9

    if watchdog_reason or rc != 0:
        tail = "\n".join(lines[-20:])
        prefix = watchdog_reason or f"Colab 执行失败 (rc={rc})"
        raise RuntimeError(f"{prefix}: {tail}" if tail else prefix)
    return lines


def _run_colab_exec_streaming(
    session_name: str,
    local_py_path: str,
    log_fp,
    on_line=None,
    overall_timeout: int = 600,
    idle_timeout: int = 240,
    retries: int = 2,
) -> List[str]:
    cmd = ["colab", "--auth", "adc", "exec", "-s", session_name, "--timeout", str(max(60, int(overall_timeout))), "-f", local_py_path]
    last_exc: Optional[Exception] = None
    for attempt in range(max(0, retries) + 1):
        try:
            return _run_colab_exec_once(
                cmd,
                log_fp=log_fp,
                on_line=on_line,
                overall_timeout=overall_timeout,
                idle_timeout=idle_timeout,
            )
        except Exception as exc:
            last_exc = exc
            msg = str(exc)
            if any(tok in msg for tok in ("长时间无输出响应", "单次执行超时", "连接中断", "异常后进程未退出")):
                _run_colab(["restart-kernel", "-s", session_name], log_fp=log_fp, check=False, timeout=25)
            if attempt < retries and _is_transient_colab_error(msg):
                emit("warning", message=f"Colab 连接瞬断，正在自动重试 ({attempt + 1}/{retries})…")
                if log_fp is not None:
                    log_fp.write(f"# retrying colab exec ({attempt + 1}/{retries}) after: {exc}\n")
                    log_fp.flush()
                time.sleep(3)
                continue
            raise
    assert last_exc is not None
    raise last_exc


def _resolve_assets_for_colab(
    index_doc: Dict[str, Any],
    req_assets: List[Dict[str, str]],
    hub_dir: str,
    log_fp,
) -> Tuple[List[Dict[str, Any]], List[Dict[str, Any]], List[Dict[str, Any]], Dict[str, str], bool]:
    tier1_assets: List[Dict[str, Any]] = []
    tier2_assets: List[Dict[str, Any]] = []
    tier3_assets: List[Dict[str, Any]] = []
    canon_rewrite: Dict[str, str] = {}
    need_hf_token = False

    for item in req_assets:
        fn, subdir = item["filename"], item["subdir"]
        resolved = resolve_asset_source(index_doc, fn, fallback_subdir=subdir)
        if not resolved:
            raise RuntimeError(f"在资产库中未找到模型 {fn}，无法定位下载地址")
        canon_fn = resolved.get("canonical_filename") or fn
        if canon_fn != fn:
            canon_rewrite[fn] = canon_fn
        target_subdir = subdir or resolved["subdir"]
        pref = resolved["preferred_source"]
        if pref == "tier1_url" and resolved["remote_url"]:
            if resolved["requires_hf_token"]:
                need_hf_token = True
            tier1_assets.append(
                {
                    "filename": canon_fn,
                    "subdir": target_subdir,
                    "url": resolved["remote_url"],
                    "size_bytes": resolved["size_bytes"],
                    "requires_hf_token": resolved["requires_hf_token"],
                }
            )
        elif resolved["gdrive_paths"]:
            tier2_assets.append(
                {
                    "filename": canon_fn,
                    "subdir": target_subdir,
                    "gdrive_paths": resolved["gdrive_paths"],
                    "size_bytes": resolved["size_bytes"],
                }
            )
        elif resolved["quark_paths"]:
            target_rel = gdrive_target_rel_for_asset(
                resolved.get("role", ""),
                resolved.get("family", ""),
                canon_fn,
            )
            emit("stage", status="syncing_assets", label=f"自动零落盘迁移夸克模型 {canon_fn} → Google Drive…", pct=18)
            mig_res = _migrate_quark_to_gdrive_core(
                asset_id=resolved.get("id", ""),
                filename=canon_fn,
                quark_path=resolved["quark_paths"][0],
                target_rel=target_rel,
                size_bytes=int(resolved.get("size_bytes") or 0),
                hub_dir=hub_dir,
                emit_progress=False,
                log_fp=log_fp,
            )
            tier2_assets.append(
                {
                    "filename": canon_fn,
                    "subdir": target_subdir,
                    "gdrive_paths": [target_rel],
                    "size_bytes": int(mig_res.get("size_bytes") or resolved.get("size_bytes") or 0),
                }
            )
        else:
            raise RuntimeError(f"模型 {fn} 缺少可用下载来源")

    return tier1_assets, tier2_assets, tier3_assets, canon_rewrite, need_hf_token


def _stage_colab_asset_creds(
    sess_name: str,
    tier2_assets: List[Dict[str, Any]],
    tier3_assets: List[Dict[str, Any]],
    need_hf_token: bool,
    log_fp,
    skip_hf_upload: bool = False,
) -> Tuple[bool, bool]:
    uploaded_hf = skip_hf_upload
    if need_hf_token and not skip_hf_upload:
        tok_path = os.environ.get("HF_TOKEN_PATH", DEFAULT_HF_TOKEN_PATH)
        if not os.path.exists(tok_path):
            raise RuntimeError("当前模型需要 HuggingFace Token，但未找到 ~/.cache/huggingface/token")
        tok_val = open(tok_path, "r", encoding="utf-8").read().strip()
        if not tok_val:
            raise RuntimeError("~/.cache/huggingface/token 为空")
        with tempfile.NamedTemporaryFile("w", delete=False, encoding="utf-8") as tf:
            tf.write(tok_val)
            hf_local_tmp = tf.name
        os.chmod(hf_local_tmp, 0o600)
        try:
            _run_colab(["upload", "-s", sess_name, hf_local_tmp, "/tmp/.grock_hf_tok"], log_fp=log_fp, check=True, timeout=60, retries=2)
            uploaded_hf = True
        finally:
            if os.path.exists(hf_local_tmp):
                os.remove(hf_local_tmp)

    gd_manifest_local = _build_gdrive_manifest_for_assets(tier2_assets, log_fp)
    if gd_manifest_local:
        try:
            _run_colab(["upload", "-s", sess_name, gd_manifest_local, "/tmp/grock_gdrive_manifest.json"], log_fp=log_fp, check=True, timeout=60, retries=2)
        finally:
            if os.path.exists(gd_manifest_local):
                os.remove(gd_manifest_local)

    if tier3_assets:
        emit("stage", status="syncing_assets", label=f"上传 {len(tier3_assets)} 个小体积 LoRA 至 Colab…", pct=20)
        for idx_t3, t3 in enumerate(tier3_assets):
            if t3.get("tmp_path"):
                continue
            tmp_dst = f"/tmp/grock_t3_{idx_t3}.bin"
            t3["tmp_path"] = tmp_dst
            _run_colab(["upload", "-s", sess_name, t3["local_mount_path"], tmp_dst], log_fp=log_fp, check=True, timeout=300, retries=2)

    return uploaded_hf, bool(gd_manifest_local)


def run_colab_job(spec: Dict[str, Any]) -> None:
    recipe = spec["recipe"]
    params = spec.get("params") or {}
    out_dir = spec["out_dir"]
    log_path = spec.get("log_path")
    gpu_type = str(spec.get("gpu_type") or "L4").upper()
    preferred_session = str(spec.get("session_name") or "").strip()
    prev_family = str(spec.get("prev_family") or "").strip()
    prefix = str(spec.get("prefix") or "studio").strip()
    hub_dir = spec.get("asset_hub_dir") or DEFAULT_ASSET_HUB_DIR

    os.makedirs(out_dir, exist_ok=True)
    if log_path:
        os.makedirs(os.path.dirname(log_path), exist_ok=True)
    log_fp = open(log_path, "a", encoding="utf-8") if log_path else None
    temp_converted_files: List[str] = []

    try:
        defaults = _input_defaults(recipe)
        merged = dict(defaults)
        for k, v in params.items():
            if v is not None:
                merged[k] = v
        params = dict(params)
        rid = str(recipe.get("id") or "")

        is_video_recipe = str(recipe.get("mediaType") or "").strip().lower() == "video"
        is_audio_recipe = str(recipe.get("mediaType") or "").strip().lower() == "audio"
        max_batch = 1 if is_audio_recipe else (2 if is_video_recipe else 4)
        batch = max(1, min(max_batch, int(merged.get("batch", 1) or 1)))
        base_seed_raw = merged.get("seed", -1)
        try:
            base_seed = int(base_seed_raw)
        except Exception:
            base_seed = -1

        local_ref_images = [str(p) for p in (merged.get("images") or []) if str(p).strip()]
        remote_image_names = [f"studio_ref_{idx}_{os.path.basename(p)}" for idx, p in enumerate(local_ref_images, start=1)]
        single_uploads: List[Tuple[str, str]] = []
        remote_single_images: Dict[str, str] = {}
        media_meta: Dict[str, Dict[str, Any]] = {}
        for sk in SINGLE_MEDIA_PARAM_KEYS:
            sp = str(merged.get(sk) or "").strip()
            if sp:
                if is_video_path(sp):
                    vinfo = probe_video_meta(sp)
                    media_meta[sk] = vinfo
                    if rid == "colab_viggle_remake" and sk == "source_video" and os.path.isfile(sp):
                        vfps = float(vinfo.get("fps") or 0.0)
                        if vfps > 0 and abs(vfps - 24.0) > 1.5:
                            ffmpeg_bin = shutil.which("ffmpeg") or "/usr/local/bin/ffmpeg"
                            fd, conv_p = tempfile.mkstemp(prefix="grock_viggle_24fps_", suffix=".mp4")
                            os.close(fd)
                            temp_converted_files.append(conv_p)
                            conv_cmd = [
                                ffmpeg_bin, "-y", "-i", sp, "-r", "24",
                                "-c:v", "libx264", "-preset", "fast", "-crf", "18", "-pix_fmt", "yuv420p",
                            ]
                            if vinfo.get("has_audio"):
                                conv_cmd.extend(["-c:a", "aac", "-b:a", "192k"])
                            conv_cmd.extend(["-movflags", "+faststart", conv_p])
                            p_conv = subprocess.run(conv_cmd, capture_output=True, text=True, timeout=180)
                            if p_conv.returncode == 0 and os.path.isfile(conv_p) and os.path.getsize(conv_p) > 0:
                                sp = conv_p
                                media_meta[sk] = probe_video_meta(sp)
                elif is_audio_path(sp):
                    media_meta[sk] = probe_audio_meta(sp)
                elif os.path.isfile(sp):
                    iw, ih = get_image_size(sp)
                    if iw > 0 and ih > 0:
                        media_meta[sk] = {"width": iw, "height": ih}
                rname = f"studio_{sk}_{os.path.basename(sp)}"
                single_uploads.append((sp, rname))
                remote_single_images[sk] = rname

        if rid == "colab_viggle_remake" and "source_video" in media_meta:
            dur_s = float(media_meta["source_video"].get("duration_sec") or 0.0)
            req_frames = _snap_viggle_frames(merged.get("frames") or 124)
            if dur_s > 0.5:
                avail_24 = int(dur_s * 24.0)
                if avail_24 >= 90 and req_frames > avail_24:
                    clamped = max(90, 5 + ((avail_24 - 5) // 17) * 17)
                    merged["frames"] = str(clamped)
                    params["frames"] = str(clamped)
                    emit("warning", message=f"源视频有效帧数约 {avail_24} 帧 (24fps)，已自动调整 Viggle Remake 输出帧数为 {clamped} 帧")

        # Dry-compile sample graph to resolve every required model & LoRA cleanly before booting GPU
        sample_graph = compile_comfy_graph(
            recipe,
            params,
            42,
            prefix,
            remote_image_names,
            remote_single_images=remote_single_images,
            media_meta=media_meta,
        )
        req_mode = str(merged.get("runtime_backend") or "auto").strip().lower()
        runtime_backend, runtime_note = select_colab_runtime(recipe, merged, gpu_type)
        if runtime_note:
            if runtime_backend == "comfyui" or runtime_note.startswith("Tela 直通"):
                emit("warning", message=runtime_note)
            else:
                emit("stage", status="syncing_assets", label=runtime_note, pct=14)

        comfy_req_assets = extract_required_assets(sample_graph)
        req_assets = extract_tela_required_assets(recipe, merged, sample_graph) if runtime_backend == "tela" else comfy_req_assets
        index_doc = load_catalog_index(hub_dir)
        tier1_assets, tier2_assets, tier3_assets, canon_rewrite, need_hf_token = _resolve_assets_for_colab(
            index_doc, req_assets, hub_dir, log_fp
        )

        sess_name, actual_hw = _ensure_studio_session(gpu_type, preferred_session, log_fp)
        active_gpu = (actual_hw or gpu_type).upper()
        if runtime_backend == "tela" and active_gpu not in TELA_SUPPORTED_GPUS:
            if req_mode == "tela":
                raise RuntimeError(f"实际分配显卡为 {active_gpu}，Tela 预编译引擎仅支持 L4 / G4")
            emit("warning", message=f"实际分配显卡为 {active_gpu}，已自动回退 ComfyUI 引擎")
            runtime_backend = "comfyui"
            if req_assets != comfy_req_assets:
                req_assets = comfy_req_assets
                tier1_assets, tier2_assets, tier3_assets, canon_rewrite, need_hf_token = _resolve_assets_for_colab(
                    index_doc, req_assets, hub_dir, log_fp
                )

        family = str(recipe.get("family") or "")
        emit(
            "lease_update",
            session_name=sess_name,
            gpu_type=actual_hw or gpu_type,
            loaded_family=prev_family,
            status="busy",
        )

        uploaded_hf_tok, has_gdrive_manifest = _stage_colab_asset_creds(
            sess_name, tier2_assets, tier3_assets, need_hf_token, log_fp
        )

        def compute_timeouts() -> Tuple[float, int, int]:
            total_b = sum(int(x.get("size_bytes") or 0) for x in (tier1_assets + tier2_assets + tier3_assets))
            total_g = total_b / (1024.0 ** 3)
            min_cap = 95.0 if (is_video_recipe or family in ("minimax_h3", "minimax_h3_video")) else 75.0
            mf_gb = max(25.0, min(min_cap, round(total_g + 12.0, 1)))
            b_to = 2400 if (total_g > 20.0 or is_video_recipe) else 1800
            p_to = 2400 if is_video_recipe else (600 if family in ("minimax_h3", "seedvr2", "flux3", "ideogram_46") else 420)
            return mf_gb, b_to, p_to

        min_free_gb, boot_timeout, per_img_timeout = compute_timeouts()
        unload_before = bool(prev_family and family and prev_family != family)

        def _make_boot_line_handler():
            def _on_boot_line(line: str) -> None:
                if line == "STAGE:installing_tela":
                    emit("stage", status="syncing_assets", label="安装并自检 Tela C++20/CUDA 引擎…", pct=28)
                elif line == "STAGE:syncing_assets":
                    emit("stage", status="syncing_assets", label="高速拉取模型权重…", pct=35)
                elif line.startswith("STAGE:pruning_disk:"):
                    emit("stage", status="syncing_assets", label=f"已清理旧模型释放 {line.split(':', 2)[2]} 磁盘…", pct=32)
                elif line.startswith("DOWNLOAD_T1:"):
                    emit("stage", status="syncing_assets", label=f"aria2c 直拉 {line.split(':', 1)[1]}…", pct=40)
                elif line.startswith("DOWNLOAD_T2:"):
                    emit("stage", status="syncing_assets", label=f"Drive v3 秒拉 {line.split(':', 1)[1]}…", pct=45)
                elif line.startswith("DOWNLOAD_PROGRESS:"):
                    lbl = _format_download_progress_label(line)
                    if lbl:
                        emit("stage", status="syncing_assets", label=lbl, pct=44)
                elif line == "STAGE:stopping_vlm":
                    emit("stage", status="syncing_assets", label="自动释放反推 VLM 显存…", pct=50)
                elif line == "STAGE:restarting_comfy":
                    emit("stage", status="starting_comfy", label="重启 ComfyUI 加载新插件…", pct=52)
                elif line == "STAGE:starting_comfy":
                    emit("stage", status="starting_comfy", label="启动 ComfyUI 服务…", pct=55)
            return _on_boot_line

        if runtime_backend == "tela":
            tela_boot_code = _generate_remote_tela_bootstrap_script(
                tier1_assets=tier1_assets,
                tier3_assets=tier3_assets,
                has_gdrive_manifest=has_gdrive_manifest,
                has_hf_token=need_hf_token,
                min_free_gb=min_free_gb,
                allow_fallback=(req_mode == "auto"),
            )
            emit("stage", status="syncing_assets", label="准备 ⚡Tela 极速引擎与模型权重…", pct=25)
            with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as tbf:
                tbf.write(tela_boot_code)
                tela_boot_path = tbf.name
            try:
                tela_lines = _run_colab_exec_streaming(
                    sess_name,
                    tela_boot_path,
                    log_fp,
                    on_line=_make_boot_line_handler(),
                    overall_timeout=boot_timeout,
                    idle_timeout=300,
                    retries=1,
                )
            finally:
                if os.path.exists(tela_boot_path):
                    os.remove(tela_boot_path)

            fail_lines = [ln.split("TELA_DOCTOR_FAIL:", 1)[1].strip() for ln in tela_lines if ln.startswith("TELA_DOCTOR_FAIL:")]
            if fail_lines:
                if req_mode != "auto":
                    raise RuntimeError(f"Tela 运行环境自检失败: {fail_lines[0]}")
                emit("warning", message=f"Colab 当前运行时 Tela 自检未通过 ({fail_lines[0]})，已自动回退 ComfyUI 执行")
                runtime_backend = "comfyui"
                if req_assets != comfy_req_assets:
                    req_assets = comfy_req_assets
                    tier1_assets, tier2_assets, tier3_assets, canon_rewrite, need_hf_token = _resolve_assets_for_colab(
                        index_doc, req_assets, hub_dir, log_fp
                    )
                    uploaded_hf_tok, has_gdrive_manifest = _stage_colab_asset_creds(
                        sess_name, tier2_assets, tier3_assets, need_hf_token, log_fp, skip_hf_upload=uploaded_hf_tok
                    )
                    min_free_gb, boot_timeout, per_img_timeout = compute_timeouts()

        if runtime_backend == "comfyui":
            boot_code = _generate_remote_bootstrap_script(
                custom_nodes=list(recipe.get("customNodes") or recipe.get("custom_nodes") or (recipe.get("comfy") or {}).get("custom_nodes") or []),
                tier1_assets=tier1_assets,
                tier3_assets=tier3_assets,
                has_gdrive_manifest=has_gdrive_manifest,
                has_hf_token=need_hf_token,
                unload_before=unload_before,
                required_node_types=extract_required_node_types(sample_graph),
                min_free_gb=min_free_gb,
            )
            emit("stage", status="syncing_assets", label="准备 ComfyUI 与模型权重…", pct=25)
            with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as bf:
                bf.write(boot_code)
                boot_path = bf.name
            try:
                _run_colab_exec_streaming(
                    sess_name,
                    boot_path,
                    log_fp,
                    on_line=_make_boot_line_handler(),
                    overall_timeout=boot_timeout,
                    idle_timeout=300,
                    retries=1,
                )
            finally:
                if os.path.exists(boot_path):
                    os.remove(boot_path)

        # Upload reference & single input media into remote input directory
        remote_input_dir = "/content/studio_input" if runtime_backend == "tela" else "/content/ComfyUI/input"
        remote_output_root = "/content/studio_output" if runtime_backend == "tela" else "/content/ComfyUI/output"
        for idx, local_p in enumerate(local_ref_images):
            if not os.path.exists(local_p):
                raise RuntimeError(f"参考图不存在: {local_p}")
            _run_colab(["upload", "-s", sess_name, local_p, f"{remote_input_dir}/{remote_image_names[idx]}"], log_fp=log_fp, check=True, timeout=120, retries=2)
        for local_p, remote_fn in single_uploads:
            if not os.path.exists(local_p):
                raise RuntimeError(f"输入素材不存在: {local_p}")
            up_timeout = 300 if is_video_path(local_p) else 120
            _run_colab(["upload", "-s", sess_name, local_p, f"{remote_input_dir}/{remote_fn}"], log_fp=log_fp, check=True, timeout=up_timeout, retries=2)

        emit(
            "lease_update",
            session_name=sess_name,
            gpu_type=actual_hw or gpu_type,
            loaded_family=family,
            loaded_models=[canon_rewrite.get(x["filename"], x["filename"]) for x in req_assets],
            status="busy",
        )

        # Stream-as-you-generate batch execution
        downloaded_files: List[str] = []
        has_video_output = False
        has_audio_output = False
        total_steps = int(merged.get("steps") or 8)
        for i in range(batch):
            if base_seed >= 0:
                seed_i = int(base_seed) + i
                if runtime_backend == "tela":
                    seed_i = seed_i & 0x7FFFFFFF
            else:
                max_seed = (2**31 - 1) if runtime_backend == "tela" else (2**53 - 1)
                seed_i = random.SystemRandom().randint(1, max_seed)
            pct = 60 + int((i / max(1, batch)) * 35)
            engine_tag = "⚡Tela " if runtime_backend == "tela" else ""
            action_verb = "正在作曲生成" if is_audio_recipe else ("正在生成视频" if is_video_recipe else "正在出图")
            emit("stage", status="running", label=f"{engine_tag}{action_verb} ({i + 1}/{batch})…", pct=pct)
            if runtime_backend == "tela":
                if is_video_recipe:
                    ext = ".wav" if (rid == "colab_minimax_h3_dub" and str(merged.get("output_format") or "mp4").lower() == "wav") else ".mp4"
                elif is_audio_recipe:
                    ext = ".mp3"
                else:
                    ext = ".png"
                remote_out_path = f"/content/studio_output/{prefix}_{i+1:02d}{ext}"
                tela_cmd = compile_tela_command(
                    recipe=recipe,
                    merged=merged,
                    seed=seed_i,
                    out_path=remote_out_path,
                    remote_image_names=remote_image_names,
                    remote_single_images=remote_single_images,
                    gpu_type=active_gpu,
                    canon_rewrite=canon_rewrite,
                )
                run_code = _generate_remote_tela_render_script(tela_cmd, out_path=remote_out_path, max_wait_sec=per_img_timeout)
            else:
                prompt_graph = compile_comfy_graph(
                    recipe,
                    params,
                    seed_i,
                    f"{prefix}_{i+1:02d}",
                    remote_image_names,
                    remote_single_images=remote_single_images,
                    media_meta=media_meta,
                )
                if canon_rewrite:
                    for node in prompt_graph.values():
                        if not isinstance(node, dict):
                            continue
                        ct = node.get("class_type", "")
                        inputs = node.get("inputs") or {}
                        for match_ct, field, _sub in NODE_ASSET_FIELDS:
                            if ct == match_ct and isinstance(inputs.get(field), str):
                                orig_val = inputs[field]
                                if orig_val in canon_rewrite:
                                    inputs[field] = canon_rewrite[orig_val]
                run_code = _generate_remote_prompt_script(prompt_graph, total_steps=total_steps, max_wait_sec=per_img_timeout)
            with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as rf:
                rf.write(run_code)
                run_path = rf.name
            t_img = time.time()
            def _on_prompt_line(line: str, idx_i: int = i, base_pct: int = pct) -> None:
                if line.startswith("TELA_STEP:"):
                    parts = line.split(":", 2)
                    if len(parts) == 3:
                        verb = "⚡Tela 生成视频" if is_video_recipe else "⚡Tela 出图"
                        emit("stage", status="running", label=f"{verb} ({idx_i + 1}/{batch} · 第 {parts[1]}/{parts[2]} 步)…", pct=min(94, base_pct + 5))
                elif line.startswith("PROMPT_HEARTBEAT:"):
                    try:
                        sec = int(line.split(":", 1)[1].strip())
                    except Exception:
                        sec = 0
                    if sec > 0:
                        mins, rem = divmod(sec, 60)
                        t_str = f"{mins}分{rem:02d}秒" if mins > 0 else f"{rem}秒"
                        verb = f"{engine_tag}{'正在生成视频' if is_video_recipe else '正在出图'}"
                        emit("stage", status="running", label=f"{verb} ({idx_i + 1}/{batch} · {t_str})…", pct=min(94, base_pct + 5))

            try:
                lines = _run_colab_exec_streaming(
                    sess_name,
                    run_path,
                    log_fp,
                    on_line=_on_prompt_line,
                    overall_timeout=per_img_timeout,
                    idle_timeout=360 if is_video_recipe else 240,
                    retries=2,
                )
            finally:
                if os.path.exists(run_path):
                    os.remove(run_path)

            elapsed_i = round(time.time() - t_img, 2)
            out_rels = [ln.split("OUTPUT_FILE:", 1)[1].strip() for ln in lines if ln.startswith("OUTPUT_FILE:")]
            if not out_rels:
                raise RuntimeError(f"第 {i + 1} 项未获取到输出文件名")

            for rel in out_rels:
                local_name = f"{prefix}_{i+1:02d}_{os.path.basename(rel)}"
                local_dst = os.path.join(out_dir, local_name)
                dl_timeout = 300 if (is_video_recipe or is_video_path(local_dst)) else 120
                _run_colab(["download", "-s", sess_name, f"{remote_output_root}/{rel}", local_dst], log_fp=log_fp, check=True, timeout=dl_timeout, retries=2)
                if rid == "colab_minimax_h3_dub" and str(merged.get("output_format") or "mp4").lower() == "wav" and is_audio_path(local_dst) and not local_dst.lower().endswith(".wav"):
                    wav_dst = os.path.splitext(local_dst)[0] + ".wav"
                    ffmpeg_bin = shutil.which("ffmpeg") or "/usr/local/bin/ffmpeg"
                    p_wav = subprocess.run([ffmpeg_bin, "-y", "-i", local_dst, wav_dst], capture_output=True, text=True, timeout=60)
                    if p_wav.returncode == 0 and os.path.isfile(wav_dst):
                        os.remove(local_dst)
                        local_dst = wav_dst
                        local_name = os.path.basename(wav_dst)
                downloaded_files.append(local_dst)
                sz = os.path.getsize(local_dst)
                meta: Dict[str, Any] = {
                    "engine": "colab_comfy",
                    "runtimeBackend": runtime_backend,
                    "recipeId": recipe.get("id"),
                    "recipeName": recipe.get("name"),
                    "family": family,
                    "gpuType": actual_hw or gpu_type,
                    "sessionName": sess_name,
                    "diffusionModel": merged.get("diffusion_model", ""),
                    "loras": merged.get("loras", []),
                    "prompt": merged.get("prompt", ""),
                    "negativePrompt": merged.get("negative_prompt", ""),
                    "seed": seed_i,
                    "steps": total_steps,
                    "elapsedSec": elapsed_i,
                }
                if is_video_path(local_dst):
                    has_video_output = True
                    vinfo = probe_video_meta(local_dst)
                    w, h = vinfo["width"], vinfo["height"]
                    out_kind = "video"
                    meta["mediaType"] = "video"
                    meta["durationSec"] = vinfo["duration_sec"]
                    meta["fps"] = vinfo["fps"]
                    meta["hasAudio"] = vinfo["has_audio"]
                elif is_audio_path(local_dst):
                    has_audio_output = True
                    ainfo = probe_audio_meta(local_dst)
                    w, h = 0, 0
                    out_kind = "audio"
                    meta["mediaType"] = "audio"
                    meta["durationSec"] = ainfo["duration_sec"]
                    meta["sampleRate"] = ainfo["sample_rate"]
                    meta["channels"] = ainfo["channels"]
                    meta["codec"] = ainfo["codec"]
                else:
                    w, h = get_image_size(local_dst)
                    out_kind = "image"
                emit(
                    "output_ready",
                    seq=len(downloaded_files),
                    kind=out_kind,
                    local_path=local_dst,
                    filename=local_name,
                    width=w,
                    height=h,
                    size_bytes=sz,
                    elapsed_sec=elapsed_i,
                    seed=seed_i,
                    meta=meta,
                )

        if not has_video_output and not has_audio_output and not is_video_recipe and not is_audio_recipe and len(downloaded_files) >= 2:
            sheet_path = os.path.join(out_dir, "contact_sheet.jpg")
            res = make_contact_sheet(downloaded_files, sheet_path)
            if res:
                sw, sh, ssz = res
                emit(
                    "output_ready",
                    seq=len(downloaded_files) + 1,
                    kind="contact_sheet",
                    local_path=sheet_path,
                    filename=os.path.basename(sheet_path),
                    width=sw,
                    height=sh,
                    size_bytes=ssz,
                    elapsed_sec=0,
                    seed=base_seed,
                    meta={
                        "engine": "colab_comfy",
                        "runtimeBackend": runtime_backend,
                        "recipeId": recipe.get("id"),
                        "recipeName": recipe.get("name"),
                        "family": family,
                        "count": len(downloaded_files),
                    },
                )

        emit("done", outputs_count=len(downloaded_files))
    except Exception as exc:
        emit("error", message=str(exc))
        sys.exit(1)
    finally:
        for tp in temp_converted_files:
            try:
                if tp and os.path.exists(tp):
                    os.remove(tp)
            except Exception:
                pass
        if log_fp is not None:
            log_fp.close()


def _ffmpeg_slice_clip(
    ffmpeg_bin: str,
    src: str,
    dst: str,
    start_sec: float,
    dur_sec: float,
    reencode: bool,
    target_fps: str,
) -> None:
    cmd: List[str] = [ffmpeg_bin, "-y"]
    if start_sec > 0:
        cmd.extend(["-ss", f"{start_sec:.3f}"])
    cmd.extend(["-i", src])
    if dur_sec > 0:
        cmd.extend(["-t", f"{dur_sec:.3f}"])
    fps_val = str(target_fps or "keep").strip()
    if (not reencode) and fps_val == "keep":
        cmd.extend(["-c", "copy", "-avoid_negative_ts", "make_zero", "-movflags", "+faststart", dst])
    else:
        cmd.extend(["-c:v", "libx264", "-preset", "fast", "-crf", "18", "-pix_fmt", "yuv420p"])
        if fps_val in ("24", "30"):
            cmd.extend(["-r", fps_val])
        cmd.extend(["-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", dst])
    proc = subprocess.run(cmd, capture_output=True, text=True, timeout=600)
    if proc.returncode != 0 or not os.path.isfile(dst) or os.path.getsize(dst) <= 0:
        tail = (proc.stderr or proc.stdout or "")[-400:].strip()
        raise RuntimeError(f"FFmpeg 处理失败: {tail}")


def run_local_ffmpeg_job(spec: Dict[str, Any]) -> None:
    recipe = spec["recipe"]
    params = spec.get("params") or {}
    out_dir = spec["out_dir"]
    prefix = str(spec.get("prefix") or "studio").strip()
    log_path = spec.get("log_path")

    os.makedirs(out_dir, exist_ok=True)
    if log_path:
        os.makedirs(os.path.dirname(log_path), exist_ok=True)

    ffmpeg_bin = shutil.which("ffmpeg") or "/usr/local/bin/ffmpeg"
    if not os.path.exists(ffmpeg_bin):
        emit("error", message="本机未找到 ffmpeg 可执行文件")
        sys.exit(1)

    t0 = time.time()
    try:
        defaults = _input_defaults(recipe)
        merged = dict(defaults)
        for k, v in params.items():
            if v is not None:
                merged[k] = v

        op = str(merged.get("op") or "trim").strip().lower()
        reencode = bool(merged.get("reencode", True))
        target_fps = str(merged.get("target_fps") or "keep").strip()
        out_files: List[str] = []

        if op == "merge":
            vids = [str(x).strip() for x in (merged.get("videos") or []) if str(x).strip()]
            if len(vids) < 2:
                raise ValueError("视频拼接模式请至少选择 2 段视频")
            for v in vids:
                if not os.path.isfile(v):
                    raise FileNotFoundError(f"视频文件不存在: {v}")
            emit("stage", status="running", label=f"⚡FFmpeg 正在拼接 {len(vids)} 段视频…", pct=40)
            metas = [probe_video_meta(v) for v in vids]
            tw = max(16, int(metas[0].get("width") or 1280))
            th = max(16, int(metas[0].get("height") or 720))
            tw -= tw % 2
            th -= th % 2
            out_fps = 24.0
            if target_fps in ("24", "30"):
                out_fps = float(target_fps)
            elif float(metas[0].get("fps") or 0) > 1.0:
                out_fps = float(metas[0]["fps"])
            inputs_args: List[str] = []
            fc_parts: List[str] = []
            concat_inputs: List[str] = []
            for idx, v in enumerate(vids):
                inputs_args.extend(["-i", v])
                fc_parts.append(
                    f"[{idx}:v]scale={tw}:{th}:force_original_aspect_ratio=decrease,"
                    f"pad={tw}:{th}:(ow-iw)/2:(oh-ih)/2,setsar=1,fps={out_fps:g},format=yuv420p[v{idx}]"
                )
                if metas[idx].get("has_audio"):
                    fc_parts.append(f"[{idx}:a]aformat=sample_fmts=fltp:sample_rates=44100:channel_layouts=stereo,aresample=async=1[a{idx}]")
                else:
                    d_fill = max(0.2, float(metas[idx].get("duration_sec") or 1.0))
                    fc_parts.append(f"anullsrc=r=44100:cl=stereo:d={d_fill:.3f}[a{idx}]")
                concat_inputs.append(f"[v{idx}][a{idx}]")
            fc = ";".join(fc_parts) + f";{''.join(concat_inputs)}concat=n={len(vids)}:v=1:a=1[vout][aout]"
            dst = os.path.join(out_dir, f"{prefix}_merged.mp4")
            cmd = [
                ffmpeg_bin, "-y", *inputs_args,
                "-filter_complex", fc,
                "-map", "[vout]", "-map", "[aout]",
                "-c:v", "libx264", "-preset", "fast", "-crf", "18", "-pix_fmt", "yuv420p",
                "-c:a", "aac", "-b:a", "192k", "-movflags", "+faststart", dst,
            ]
            proc = subprocess.run(cmd, capture_output=True, text=True, timeout=600)
            if proc.returncode != 0 or not os.path.isfile(dst) or os.path.getsize(dst) <= 0:
                tail = (proc.stderr or proc.stdout or "")[-400:].strip()
                raise RuntimeError(f"FFmpeg 拼接失败: {tail}")
            out_files.append(dst)

        else:
            src = str(merged.get("source_video") or "").strip()
            if not src or not os.path.isfile(src):
                raise FileNotFoundError(f"源视频不存在: {src}")
            vinfo = probe_video_meta(src)
            total_dur = float(vinfo.get("duration_sec") or 0.0)

            if op == "trim":
                start_sec = max(0.0, float(merged.get("start_sec") or 0.0))
                dur_sec = max(0.0, float(merged.get("duration_sec") or 0.0))
                emit("stage", status="running", label="⚡FFmpeg 正在裁切视频…", pct=45)
                dst = os.path.join(out_dir, f"{prefix}_trim.mp4")
                _ffmpeg_slice_clip(ffmpeg_bin, src, dst, start_sec, dur_sec, reencode, target_fps)
                out_files.append(dst)

            elif op == "split_even":
                seg_sec = max(1.0, float(merged.get("segment_sec") or 5.0))
                emit("stage", status="running", label=f"⚡FFmpeg 按 {seg_sec:g} 秒均分切段…", pct=40)
                if total_dur > 0:
                    cursor = 0.0
                    idx = 1
                    while cursor + 0.25 < total_dur and idx <= 50:
                        rem = min(seg_sec, total_dur - cursor)
                        dst = os.path.join(out_dir, f"{prefix}_part_{idx:02d}.mp4")
                        _ffmpeg_slice_clip(ffmpeg_bin, src, dst, cursor, rem, reencode, target_fps)
                        out_files.append(dst)
                        cursor += seg_sec
                        idx += 1
                else:
                    pat = os.path.join(out_dir, f"{prefix}_part_%02d.mp4")
                    cmd = [ffmpeg_bin, "-y", "-i", src, "-f", "segment", "-segment_time", f"{seg_sec:g}", "-reset_timestamps", "1"]
                    if (not reencode) and target_fps == "keep":
                        cmd.extend(["-c", "copy"])
                    else:
                        cmd.extend(["-c:v", "libx264", "-preset", "fast", "-crf", "18", "-pix_fmt", "yuv420p", "-force_key_frames", f"expr:gte(t,n_forced*{seg_sec:g})"])
                        if target_fps in ("24", "30"):
                            cmd.extend(["-r", target_fps])
                        cmd.extend(["-c:a", "aac", "-b:a", "192k"])
                    cmd.append(pat)
                    proc = subprocess.run(cmd, capture_output=True, text=True, timeout=600)
                    if proc.returncode != 0:
                        raise RuntimeError(f"FFmpeg 切分失败: {(proc.stderr or '')[-400:].strip()}")
                    out_files.extend(sorted(
                        os.path.join(out_dir, fn) for fn in os.listdir(out_dir) if fn.startswith(f"{prefix}_part_") and fn.endswith(".mp4")
                    ))

            elif op == "split_scene":
                thr = max(0.05, min(0.95, float(merged.get("scene_threshold") or 0.3)))
                emit("stage", status="running", label="⚡FFmpeg 分析画面切镜点…", pct=30)
                detect_cmd = [
                    ffmpeg_bin, "-i", src,
                    "-vf", f"select='gt(scene,{thr:g})',showinfo",
                    "-f", "null", "-",
                ]
                p_det = subprocess.run(detect_cmd, capture_output=True, text=True, timeout=300)
                raw_pts = [float(m.group(1)) for m in re.finditer(r"pts_time:([0-9]+(?:\.[0-9]+)?)", (p_det.stderr or "") + "\n" + (p_det.stdout or ""))]
                cuts: List[float] = []
                last_t = 0.0
                for pt in raw_pts:
                    if pt - last_t >= 0.8 and (total_dur <= 0 or pt <= total_dur - 0.8):
                        cuts.append(round(pt, 3))
                        last_t = pt
                    if len(cuts) >= 49:
                        break
                if not cuts:
                    emit("warning", message="未检测到明显画面切镜，已输出完整标准化视频")
                    dst = os.path.join(out_dir, f"{prefix}_scene_01.mp4")
                    _ffmpeg_slice_clip(ffmpeg_bin, src, dst, 0.0, 0.0, reencode, target_fps)
                    out_files.append(dst)
                else:
                    bounds = [0.0] + cuts + ([total_dur] if total_dur > 0 else [cuts[-1] + 5.0])
                    emit("stage", status="running", label=f"⚡FFmpeg 按 {len(bounds)-1} 个镜头导出切片…", pct=55)
                    for idx in range(len(bounds) - 1):
                        s_t = bounds[idx]
                        e_t = bounds[idx + 1]
                        d_t = max(0.25, e_t - s_t) if idx < len(bounds) - 2 else (max(0.25, e_t - s_t) if total_dur > 0 else 0.0)
                        dst = os.path.join(out_dir, f"{prefix}_scene_{idx+1:02d}.mp4")
                        _ffmpeg_slice_clip(ffmpeg_bin, src, dst, s_t, d_t, reencode, target_fps)
                        out_files.append(dst)
            else:
                raise ValueError(f"不支持的本地视频操作: {op}")

        if not out_files:
            raise RuntimeError("FFmpeg 未输出任何视频文件")

        elapsed = round(time.time() - t0, 2)
        for seq, fpath in enumerate(out_files, start=1):
            mv = probe_video_meta(fpath)
            sz = os.path.getsize(fpath)
            emit(
                "output_ready",
                seq=seq,
                kind="video",
                local_path=fpath,
                filename=os.path.basename(fpath),
                width=mv["width"],
                height=mv["height"],
                size_bytes=sz,
                elapsed_sec=round(elapsed / max(1, len(out_files)), 2),
                seed=0,
                meta={
                    "engine": "local_ffmpeg",
                    "recipeId": recipe.get("id"),
                    "recipeName": recipe.get("name"),
                    "family": recipe.get("family"),
                    "mediaType": "video",
                    "op": op,
                    "durationSec": mv["duration_sec"],
                    "fps": mv["fps"],
                    "hasAudio": mv["has_audio"],
                },
            )
        emit("done", outputs_count=len(out_files))
    except Exception as exc:
        emit("error", message=str(exc))
        sys.exit(1)


# ---------------------------------------------------------------------------
# Zero-Disk Quark -> Google Drive Background Asset Migration (`migrate-gdrive`)
# ---------------------------------------------------------------------------


def _resolve_openlist_source(quark_entry: str) -> Tuple[str, Optional[str]]:
    s = (quark_entry or "").strip()
    if not s:
        raise ValueError("quark_path is required")
    if s.startswith("quark_ai_pool/"):
        rel = s[len("quark_ai_pool/") :].lstrip("/")
        return f"openlist:quark/AI生图资产库/{rel}", f"/mnt/quark/quark/AI生图资产库/{rel}"
    if s.startswith("/mnt/quark/quark/"):
        rel = s[len("/mnt/quark/quark/") :].lstrip("/")
        return f"openlist:quark/{rel}", s
    if s.startswith("/mnt/"):
        return s, s
    rel = s.lstrip("/")
    return f"openlist:quark/{rel}", f"/mnt/quark/quark/{rel}"


def parse_rclone_progress(line: str) -> Optional[Tuple[int, str]]:
    m = re.search(r"(\d{1,3})\s*%", line or "")
    if not m:
        return None
    pct = max(0, min(100, int(m.group(1))))
    m_spd = re.search(r"([0-9.]+\s*[KMGT]?i?B/s)", line or "")
    speed = m_spd.group(1).strip() if m_spd else ""
    return pct, speed


def _rclone_stat_remote_file(remote_path: str, env: Dict[str, str]) -> Optional[int]:
    p = subprocess.run(
        ["rclone", "lsjson", remote_path, "--no-mimetype"],
        env=env,
        capture_output=True,
        text=True,
        timeout=30,
    )
    if p.returncode != 0:
        return None
    try:
        arr = json.loads(p.stdout or "[]")
    except Exception:
        return None
    if not isinstance(arr, list) or not arr:
        return None
    item = arr[0]
    if item.get("IsDir"):
        return None
    return int(item.get("Size") or 0)


def _atomic_write_text(path: str, content: str) -> None:
    d = os.path.dirname(path)
    os.makedirs(d, exist_ok=True)
    tmp = f"{path}.tmp.{os.getpid()}"
    with open(tmp, "w", encoding="utf-8") as f:
        f.write(content)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)


def update_catalog_gdrive_entry(hub_dir: str, asset_id: str, filename: str, target_rel: str) -> bool:
    catalog_dir = os.path.join(hub_dir or DEFAULT_ASSET_HUB_DIR, "catalog")
    lock_path = os.path.join(catalog_dir, ".index.lock")
    os.makedirs(catalog_dir, exist_ok=True)

    rel = target_rel.strip().lstrip("/")
    fn_lower = (filename or "").strip().lower()
    updated = False

    with open(lock_path, "w", encoding="utf-8") as lock_fp:
        fcntl.flock(lock_fp, fcntl.LOCK_EX)
        try:
            idx_path = os.path.join(catalog_dir, "index.json")
            if os.path.exists(idx_path):
                with open(idx_path, "r", encoding="utf-8") as f:
                    doc = json.load(f)
                models = doc.get("models") or []
                for m in models:
                    match_id = bool(asset_id and m.get("id") == asset_id)
                    cf = (m.get("canonical_filename") or "").strip().lower()
                    aliases = [str(a).strip().lower() for a in (m.get("aliases") or [])]
                    match_name = bool(fn_lower and (cf == fn_lower or fn_lower in aliases))
                    if match_id or match_name:
                        sources = m.setdefault("sources", {})
                        gd = list(sources.get("gdrive") or [])
                        if rel not in gd:
                            gd.append(rel)
                        sources["gdrive"] = gd
                        if m.get("preferred_source") in (None, "", "tier3_quark"):
                            m["preferred_source"] = "tier2_gdrive"
                        updated = True
                        break
                if updated:
                    doc["generated_at"] = time.strftime("%Y-%m-%dT%H:%M:%S+00:00", time.gmtime())
                    _atomic_write_text(idx_path, json.dumps(doc, ensure_ascii=False, indent=2) + "\n")

            models_yaml_path = os.path.join(catalog_dir, "models.yaml")
            if os.path.exists(models_yaml_path):
                try:
                    import yaml  # type: ignore

                    with open(models_yaml_path, "r", encoding="utf-8") as f:
                        y_doc = yaml.safe_load(f) or {}
                    y_updated = False
                    for m in y_doc.get("models") or []:
                        match_id = bool(asset_id and m.get("id") == asset_id)
                        cf = (m.get("canonical_filename") or "").strip().lower()
                        aliases = [str(a).strip().lower() for a in (m.get("aliases") or [])]
                        match_name = bool(fn_lower and (cf == fn_lower or fn_lower in aliases))
                        if match_id or match_name:
                            sources = m.setdefault("sources", {})
                            gd = list(sources.get("gdrive") or [])
                            if rel not in gd:
                                gd.append(rel)
                            sources["gdrive"] = gd
                            if m.get("preferred_source") in (None, "", "tier3_quark"):
                                m["preferred_source"] = "tier2_gdrive"
                            y_updated = True
                            break
                    if y_updated:
                        if "generated_at" in y_doc:
                            y_doc["generated_at"] = time.strftime("%Y-%m-%dT%H:%M:%S+00:00", time.gmtime())
                        _atomic_write_text(models_yaml_path, yaml.safe_dump(y_doc, sort_keys=False, allow_unicode=True))
                except Exception:
                    pass
        finally:
            fcntl.flock(lock_fp, fcntl.LOCK_UN)

    return updated


def _migrate_quark_to_gdrive_core(
    asset_id: str,
    filename: str,
    quark_path: str,
    target_rel: str,
    size_bytes: int = 0,
    hub_dir: str = DEFAULT_ASSET_HUB_DIR,
    emit_progress: bool = True,
    log_fp=None,
    on_proc=None,
) -> Dict[str, Any]:
    target_clean = target_rel.strip().lstrip("/")
    if not target_clean:
        raise ValueError("target_rel is required")
    dst_remote = f"gdrive:comfy_models/{target_clean}"
    env = build_rclone_env()

    if emit_progress:
        emit("stage", status="running", label="检查 Google Drive 目标文件…", pct=5)
    existing_size = _rclone_stat_remote_file(dst_remote, env)
    if existing_size is not None and existing_size > 0 and (size_bytes <= 0 or existing_size == size_bytes):
        if emit_progress:
            emit("stage", status="running", label="Google Drive 已存在相同文件，跳过传输…", pct=92)
        update_catalog_gdrive_entry(hub_dir, asset_id, filename, target_clean)
        return {"target_gdrive_path": target_clean, "size_bytes": existing_size, "skipped": True}

    ol_src, mount_fallback = _resolve_openlist_source(quark_path)
    src_arg = ol_src
    if ol_src.startswith("openlist:"):
        ol_size = _rclone_stat_remote_file(ol_src, env)
        if ol_size is None:
            if mount_fallback and os.path.isfile(mount_fallback):
                src_arg = mount_fallback
            else:
                raise RuntimeError(f"在 OpenList 与本地挂载中均未找到源文件: {ol_src}")
        elif size_bytes <= 0:
            size_bytes = ol_size

    if emit_progress:
        emit("stage", status="running", label="正在从夸克直传 Google Drive…", pct=10)
    else:
        emit("stage", status="syncing_assets", label=f"零落盘迁移 {filename} → Google Drive…", pct=19)

    cmd = [
        "rclone",
        "copyto",
        src_arg,
        dst_remote,
        "--stats=2s",
        "--stats-one-line",
        "--stats-log-level",
        "NOTICE",
        "--retries=3",
        "--low-level-retries=5",
        "--drive-chunk-size=32M",
    ]
    proc = subprocess.Popen(
        cmd,
        env=env,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        start_new_session=True,
    )
    if on_proc is not None:
        on_proc(proc)
    lines: List[str] = []
    last_stage_emit = 0.0
    try:
        assert proc.stdout is not None
        for raw in proc.stdout:
            line = raw.rstrip("\r\n")
            lines.append(line)
            prog = parse_rclone_progress(line)
            if prog is not None:
                raw_pct, speed = prog
                if emit_progress:
                    mapped_pct = 10 + int(raw_pct * 0.80)
                    lbl = f"迁移中 {raw_pct}% ({speed})" if speed else f"迁移中 {raw_pct}%"
                    emit("progress", pct=mapped_pct, speed=speed, label=lbl)
                else:
                    now_m = time.monotonic()
                    if now_m - last_stage_emit >= 3.0 or raw_pct >= 100:
                        last_stage_emit = now_m
                        detail = f"{raw_pct}%, {speed}" if speed else f"{raw_pct}%"
                        emit("stage", status="syncing_assets", label=f"零落盘迁移 {filename} → Drive ({detail})…", pct=19)
        rc = proc.wait()
        if log_fp is not None:
            tail = "\n".join(lines[-10:])
            log_fp.write(f"$ {' '.join(cmd)} (rc={rc})\n{tail}\n")
            log_fp.flush()
        if rc != 0:
            tail = "\n".join(lines[-10:])
            raise RuntimeError(f"rclone 迁移失败 (rc={rc}): {tail}")
    finally:
        _kill_proc_group(proc)
        if on_proc is not None:
            on_proc(None)

    if emit_progress:
        emit("stage", status="running", label="校验 Google Drive 文件大小并刷新目录…", pct=94)
    verified_size = _rclone_stat_remote_file(dst_remote, env)
    if verified_size is None or verified_size <= 0:
        raise RuntimeError(f"上传后未在 Google Drive 校验到目标文件: {dst_remote}")
    if size_bytes > 0 and verified_size != size_bytes:
        raise RuntimeError(f"文件大小不一致 (期望 {size_bytes}, Drive 实测 {verified_size})")

    update_catalog_gdrive_entry(hub_dir, asset_id, filename, target_clean)
    return {"target_gdrive_path": target_clean, "size_bytes": verified_size, "skipped": False}


def cmd_migrate_gdrive(
    asset_id: str,
    filename: str,
    quark_path: str,
    target_rel: str,
    size_bytes: int = 0,
    hub_dir: str = DEFAULT_ASSET_HUB_DIR,
) -> None:
    holder: Dict[str, Optional[subprocess.Popen]] = {"proc": None}

    def _on_term(_signum, _frame):
        _kill_proc_group(holder["proc"])
        sys.exit(143)

    signal.signal(signal.SIGTERM, _on_term)

    try:
        res = _migrate_quark_to_gdrive_core(
            asset_id=asset_id,
            filename=filename,
            quark_path=quark_path,
            target_rel=target_rel,
            size_bytes=size_bytes,
            hub_dir=hub_dir,
            emit_progress=True,
            on_proc=lambda p: holder.__setitem__("proc", p),
        )
        emit(
            "done",
            target_gdrive_path=res["target_gdrive_path"],
            size_bytes=res["size_bytes"],
            skipped=bool(res.get("skipped")),
        )
    except Exception as exc:
        _kill_proc_group(holder["proc"])
        emit("error", message=str(exc))
        sys.exit(1)


# ---------------------------------------------------------------------------
# Colab Resident llama-server Reverse Prompt (`reverse-prompt-colab`)
# ---------------------------------------------------------------------------


def strip_thinking_tags(text: str) -> str:
    s = (text or "").strip()
    s = re.sub(r"<think>[\s\S]*?</think>", "", s, flags=re.IGNORECASE).strip()
    s = re.sub(r"<think>[\s\S]*$", "", s, flags=re.IGNORECASE).strip()
    if s.startswith("```") and s.endswith("```"):
        lines = s.splitlines()
        if len(lines) >= 2:
            s = "\n".join(lines[1:-1]).strip()
    if len(s) >= 2 and s[0] == s[-1] and s[0] in ('"', "'"):
        s = s[1:-1].strip()
    elif len(s) >= 2 and s[0] == "“" and s[-1] == "”":
        s = s[1:-1].strip()
    return s


def pair_vlm_mmproj(model_filename: str, index_doc: Dict[str, Any]) -> str:
    fn = (model_filename or "").strip()
    if not fn:
        raise ValueError("VLM model filename is required")
    low = fn.lower()
    if "mmproj" in low:
        raise ValueError(f"{fn} 是视觉投影组件 (mmproj)，请选择主语言权重 GGUF")

    candidates: List[str] = []
    if "deepseek-v4-pro-qwen3.5-9b" in low:
        if "q6_k" in low:
            candidates = [
                "DeepSeek-V4-Pro-Qwen3.5-9B-UNCENSORED-heretic.mmproj-f16.gguf",
                "DeepSeek-V4-Pro-Qwen3.5-9B-UNCENSORED-heretic.mmproj-Q8_0.gguf",
            ]
        else:
            candidates = [
                "DeepSeek-V4-Pro-Qwen3.5-9B-UNCENSORED-heretic.mmproj-Q8_0.gguf",
                "DeepSeek-V4-Pro-Qwen3.5-9B-UNCENSORED-heretic.mmproj-f16.gguf",
            ]
    elif "hauhaucs" in low or "heretic-v2" in low:
        candidates = [
            "mmproj-Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-BF16.gguf",
            "mmproj-Qwen3.5-9B-BF16.gguf",
        ]
    elif "qwen3.5-4b" in low:
        candidates = [
            "mmproj-Qwen3.5-4B-BF16.gguf",
            "mmproj-Qwen3.5-4B-F16.gguf",
        ]
    elif "qwen3.5-9b" in low:
        candidates = [
            "mmproj-Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-BF16.gguf",
            "mmproj-Qwen3.5-9B-BF16.gguf",
        ]

    for cand in candidates:
        if resolve_asset_source(index_doc, cand):
            return cand

    # Generic fallback across index_doc llm_vlm mmproj entries
    mm_items = [
        m for m in (index_doc.get("models") or [])
        if (m.get("role") or "").lower() == "llm_vlm" and "mmproj" in (m.get("canonical_filename") or "").lower()
    ]
    size_tag = "4b" if "4b" in low else "9b" if "9b" in low else ""
    tier1_hits = [m for m in mm_items if (not size_tag or size_tag in (m.get("canonical_filename") or "").lower()) and m.get("preferred_source") == "tier1_url"]
    any_hits = [m for m in mm_items if (not size_tag or size_tag in (m.get("canonical_filename") or "").lower())]
    for pool in (tier1_hits, any_hits, mm_items):
        if pool:
            return pool[0]["canonical_filename"]

    raise RuntimeError(f"未在资产库找到与 {fn} 匹配的 mmproj 视觉投影文件")


def _generate_remote_llama_script(
    mode: str,
    model_asset: Dict[str, Any],
    mmproj_asset: Optional[Dict[str, Any]],
    image_remote_path: str,
    instruction: str,
    system_prompt: str,
    user_message: str,
    has_gdrive_manifest: bool,
    has_hf_token: bool,
    idle_timeout_sec: int = LLAMA_IDLE_TIMEOUT_SEC,
    max_tokens: int = 0,
) -> str:
    cfg_json = json.dumps(
        {
            "mode": mode,
            "model": model_asset,
            "mmproj": mmproj_asset or {},
            "image_remote_path": image_remote_path,
            "instruction": instruction,
            "system_prompt": system_prompt,
            "user_message": user_message,
            "has_gdrive_manifest": bool(has_gdrive_manifest),
            "has_hf_token": bool(has_hf_token),
            "port": LLAMA_SERVER_PORT,
            "idle_timeout_sec": int(idle_timeout_sec or LLAMA_IDLE_TIMEOUT_SEC),
            "max_tokens": int(max_tokens or 0),
            "llama_bin_url": LLAMA_CPP_BIN_URL,
            "llama_cudart_url": LLAMA_CPP_CUDART_URL,
        },
        ensure_ascii=False,
    )
    return f'''import base64
import json
import os
import shutil
import struct
import subprocess
import sys
import time
import urllib.error
import urllib.request

CFG = json.loads({cfg_json!r})
LLAMA_DIR = "/content/llama_cpp"
VLM_DIR = "/content/vlm_models"
STATE_PATH = "/tmp/grock_llama_state.json"
WATCHDOG_PATH = "/tmp/grock_llama_watchdog.py"
LOG_PATH = "/content/llama_server.log"
GD_MANIFEST_PATH = "/tmp/grock_gdrive_manifest.json"
HF_TOK_PATH = "/tmp/.grock_hf_tok"
PORT = int(CFG.get("port") or {LLAMA_SERVER_PORT})
IDLE_SEC = int(CFG.get("idle_timeout_sec") or {LLAMA_IDLE_TIMEOUT_SEC})
OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({{}}))


def run(cmd, check=True):
    p = subprocess.run(cmd, shell=True, text=True)
    if check and p.returncode != 0:
        raise RuntimeError(f"Command failed ({{p.returncode}}): {{cmd}}")
    return p.returncode


def llama_is_up():
    try:
        with OPENER.open(f"http://127.0.0.1:{{PORT}}/health", timeout=2) as r:
            return r.status == 200
    except Exception:
        return False


def stop_existing_llama():
    run(f'pkill -f "{{WATCHDOG_PATH}}"', check=False)
    run(f'pkill -f "llama-server.*--port {{PORT}}"', check=False)
    deadline = time.time() + 8
    while time.time() < deadline:
        if not llama_is_up():
            break
        time.sleep(0.5)
    if llama_is_up():
        run(f'pkill -9 -f "llama-server.*--port {{PORT}}"', check=False)
        deadline2 = time.time() + 4
        while time.time() < deadline2 and llama_is_up():
            time.sleep(0.5)
    if os.path.exists(STATE_PATH):
        os.remove(STATE_PATH)


def free_comfy_vram():
    try:
        req = urllib.request.Request(
            "http://127.0.0.1:8188/free",
            data=b'{{"unload_models":true,"free_memory":true}}',
            headers={{"Content-Type": "application/json"}},
        )
        with OPENER.open(req, timeout=15) as r:
            r.read()
        time.sleep(1.5)
    except Exception:
        pass


def find_llama_bin_and_libs(root):
    bin_path = ""
    lib_dirs = []
    if not os.path.exists(root):
        return "", []
    seen_libs = set()
    for dirpath, _dirnames, filenames in os.walk(root):
        for fn in filenames:
            fp = os.path.join(dirpath, fn)
            if fn == "llama-server" and os.access(fp, os.X_OK):
                bin_path = fp
            if ".so" in fn and dirpath not in seen_libs:
                seen_libs.add(dirpath)
                lib_dirs.append(dirpath)
    return bin_path, lib_dirs


def check_gguf(path, min_bytes=1048576):
    if not os.path.exists(path):
        raise RuntimeError(f"Missing GGUF {{path}}")
    sz = os.path.getsize(path)
    if sz < min_bytes:
        raise RuntimeError(f"GGUF too small {{path}}: {{sz}}")
    with open(path, "rb") as f:
        hdr = f.read(4)
    if hdr != b"GGUF":
        raise RuntimeError(f"Invalid GGUF header in {{path}}: {{hdr!r}}")


def aria_fetch(url, dst_dir, dst_name, expected_bytes=0, hf_token=""):
    dst_path = os.path.join(dst_dir, dst_name)
    cmd = [
        "aria2c", "-c", "-x", "8", "-s", "8", "-k", "4M",
        "--file-allocation=none", "--connect-timeout=20", "--timeout=180",
        "--console-log-level=warn", "-d", dst_dir, "-o", dst_name,
    ]
    if hf_token:
        cmd.extend(["--header", f"Authorization: Bearer {{hf_token}}"])
    cmd.append(url)
    err_log = "/tmp/grock_llama_aria.err"
    with open(err_log, "w", encoding="utf-8", errors="replace") as ef:
        p = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=ef, text=True)
        start_ts = time.time()
        last_progress_ts = start_ts
        last_emit_ts = start_ts
        last_written = -1
        while p.poll() is None:
            time.sleep(2)
            now = time.time()
            written = 0
            try:
                st = os.stat(dst_path)
                blocks = getattr(st, "st_blocks", 0)
                written = (blocks * 512) if blocks > 0 else st.st_size
            except OSError:
                written = 0
            if written > last_written:
                last_written = written
                last_progress_ts = now
            if (now - last_emit_ts) >= 15.0 and ((now - last_progress_ts) <= 180.0 or (now - start_ts) <= 30.0):
                last_emit_ts = now
                speed_mbs = (written / 1048576.0) / max(1.0, now - start_ts)
                print(f"DOWNLOAD_PROGRESS:{{dst_name}}:{{written / 1048576:.0f}}:{{expected_bytes / 1048576:.0f}}:{{speed_mbs:.1f}}", flush=True)
    if p.returncode != 0:
        tail = ""
        try:
            tail = open(err_log, "r", encoding="utf-8", errors="replace").read()[-600:].strip()
        except Exception:
            pass
        raise RuntimeError(f"aria2c failed for {{dst_name}} (rc={{p.returncode}}): {{tail}}")


def ensure_vlm_disk_space(keep_names, min_free_gb=20.0):
    scan_roots = [VLM_DIR, "/content/ComfyUI/models"]
    for root in scan_roots:
        if not os.path.exists(root):
            continue
        for dirpath, _dn, fns in os.walk(root):
            for fn in fns:
                if fn.endswith(".part") or fn.endswith(".aria2"):
                    stem = fn[:-5] if fn.endswith(".part") else fn[:-6]
                    if stem not in keep_names:
                        try:
                            os.remove(os.path.join(dirpath, fn))
                        except OSError:
                            pass
    target_bytes = int(min_free_gb * 1024 * 1024 * 1024)
    try:
        if shutil.disk_usage("/content").free >= target_bytes:
            return
    except OSError:
        return
    cands = []
    exts = (".safetensors", ".gguf", ".ckpt", ".pt", ".pth", ".bin")
    for root in scan_roots:
        if not os.path.exists(root):
            continue
        for dirpath, _dn, fns in os.walk(root):
            for fn in fns:
                if not fn.lower().endswith(exts) or fn in keep_names:
                    continue
                fp = os.path.join(dirpath, fn)
                try:
                    st = os.stat(fp)
                    cands.append((st.st_mtime, st.st_size, fp))
                except OSError:
                    pass
    cands.sort(key=lambda x: x[0])
    freed = 0
    for _mt, sz, fp in cands:
        try:
            os.remove(fp)
            if os.path.exists(fp + ".aria2"):
                os.remove(fp + ".aria2")
            freed += sz
        except OSError:
            continue
        try:
            if shutil.disk_usage("/content").free >= target_bytes:
                break
        except OSError:
            break
    if freed > 0:
        print(f"STAGE:pruning_disk:{{freed / (1024**3):.1f}}GB", flush=True)


def ensure_llama_cpp():
    llama_bin, lib_dirs = find_llama_bin_and_libs(LLAMA_DIR)
    if llama_bin and any(any(".so" in f for f in os.listdir(d)) for d in lib_dirs):
        return llama_bin, lib_dirs
    print("STAGE:installing_llama", flush=True)
    if shutil.which("aria2c") is None:
        run("apt-get -qq update && apt-get -qq install -y aria2", check=False)
    os.makedirs(LLAMA_DIR, exist_ok=True)
    for idx, url in enumerate((CFG["llama_bin_url"], CFG["llama_cudart_url"])):
        arc_name = f"grock_llama_pkg_{{idx}}.tar.gz"
        arc_path = os.path.join("/tmp", arc_name)
        aria_fetch(url, "/tmp", arc_name)
        run(f"tar -xzf {{arc_path!r}} -C {{LLAMA_DIR!r}}")
        if os.path.exists(arc_path):
            os.remove(arc_path)
    llama_bin, lib_dirs = find_llama_bin_and_libs(LLAMA_DIR)
    if not llama_bin:
        raise RuntimeError("解压后未找到 llama-server 可执行文件")
    return llama_bin, lib_dirs


def ensure_vlm_files():
    os.makedirs(VLM_DIR, exist_ok=True)
    hf_tok = ""
    if CFG.get("has_hf_token") and os.path.exists(HF_TOK_PATH):
        with open(HF_TOK_PATH, "r", encoding="utf-8") as f:
            hf_tok = f.read().strip()
    gd_by_name = {{}}
    gd_tok = ""
    if CFG.get("has_gdrive_manifest") and os.path.exists(GD_MANIFEST_PATH):
        with open(GD_MANIFEST_PATH, "r", encoding="utf-8") as f:
            manifest = json.load(f)
        gd_tok = manifest.get("access_token") or ""
        for item in manifest.get("files") or []:
            gd_by_name[item["name"]] = item

    role_keys = ("model", "mmproj") if (CFG.get("mode") or "reverse") == "reverse" else ("model",)
    resolved_paths = {{}}
    try:
        for role_key in role_keys:
            asset = CFG.get(role_key) or {{}}
            fn = asset.get("filename") or ""
            if not fn:
                continue
            dst = os.path.join(VLM_DIR, fn)
            valid = False
            if os.path.exists(dst):
                try:
                    check_gguf(dst)
                    valid = True
                except Exception:
                    os.remove(dst)
            if not valid:
                print(f"STAGE:downloading_vlm:{{fn}}", flush=True)
                url = asset.get("url") or ""
                gd_item = gd_by_name.get(fn)
                if url:
                    if shutil.which("aria2c") is None:
                        run("apt-get -qq update && apt-get -qq install -y aria2", check=False)
                    aria_fetch(
                        url,
                        VLM_DIR,
                        fn,
                        expected_bytes=int(asset.get("size_bytes") or 0),
                        hf_token=hf_tok if asset.get("requires_hf_token") else "",
                    )
                elif gd_item and gd_tok:
                    req = urllib.request.Request(
                        f"https://www.googleapis.com/drive/v3/files/{{gd_item['id']}}?alt=media",
                        headers={{"Authorization": f"Bearer {{gd_tok}}"}},
                    )
                    tmp_dst = dst + ".part"
                    total_bytes = int(gd_item.get("size") or asset.get("size_bytes") or 0)
                    start_ts = time.time()
                    last_emit_ts = start_ts
                    done_bytes = 0
                    with OPENER.open(req, timeout=300) as resp, open(tmp_dst, "wb") as out:
                        if total_bytes <= 0:
                            try:
                                total_bytes = int(resp.headers.get("Content-Length") or 0)
                            except Exception:
                                total_bytes = 0
                        while True:
                            chunk = resp.read(4 * 1024 * 1024)
                            if not chunk:
                                break
                            out.write(chunk)
                            done_bytes += len(chunk)
                            now = time.time()
                            if (now - last_emit_ts) >= 12.0:
                                last_emit_ts = now
                                speed_mbs = (done_bytes / 1048576.0) / max(1.0, now - start_ts)
                                print(f"DOWNLOAD_PROGRESS:{{fn}}:{{done_bytes / 1048576:.0f}}:{{total_bytes / 1048576:.0f}}:{{speed_mbs:.1f}}", flush=True)
                    os.replace(tmp_dst, dst)
                else:
                    raise RuntimeError(f"缺少 {{fn}} 的可用下载地址")
                check_gguf(dst)
            resolved_paths[role_key] = dst
    finally:
        if os.path.exists(GD_MANIFEST_PATH):
            os.remove(GD_MANIFEST_PATH)
        if os.path.exists(HF_TOK_PATH):
            os.remove(HF_TOK_PATH)
    return resolved_paths["model"], resolved_paths.get("mmproj", "")


def start_watchdog():
    wd_code = f"""import json, os, signal, time
STATE = {{STATE_PATH!r}}
IDLE = {{IDLE_SEC}}
while True:
    time.sleep(15)
    try:
        with open(STATE, 'r', encoding='utf-8') as f:
            st = json.load(f)
    except Exception:
        break
    pid = int(st.get('pid') or 0)
    last_used = float(st.get('last_used') or 0)
    if pid <= 0:
        break
    try:
        os.kill(pid, 0)
    except OSError:
        if os.path.exists(STATE):
            try: os.remove(STATE)
            except Exception: pass
        break
    if time.time() - last_used >= IDLE:
        try: os.kill(pid, signal.SIGTERM)
        except Exception: pass
        time.sleep(5)
        try: os.kill(pid, signal.SIGKILL)
        except Exception: pass
        if os.path.exists(STATE):
            try: os.remove(STATE)
            except Exception: pass
        break
"""
    with open(WATCHDOG_PATH, "w", encoding="utf-8") as wf:
        wf.write(wd_code)
    subprocess.Popen(
        ["python3", WATCHDOG_PATH],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        start_new_session=True,
        close_fds=True,
    )


def touch_state(model_name, mmproj_name, pid=None):
    st = {{"model": model_name, "mmproj": mmproj_name, "pid": pid or 0, "last_used": time.time()}}
    if pid is None and os.path.exists(STATE_PATH):
        try:
            old = json.load(open(STATE_PATH, "r", encoding="utf-8"))
            st["pid"] = old.get("pid") or 0
        except Exception:
            pass
    tmp = STATE_PATH + ".tmp"
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(st, f)
    os.replace(tmp, STATE_PATH)


def main_remote():
    mode = CFG.get("mode") or "reverse"
    model_name = CFG["model"]["filename"]
    mmproj_name = (CFG.get("mmproj") or {{}}).get("filename") or ""
    img_path = CFG.get("image_remote_path") or ""
    hot_hit = False
    save_mmproj = mmproj_name

    try:
        cur_state = {{}}
        if os.path.exists(STATE_PATH):
            try:
                with open(STATE_PATH, "r", encoding="utf-8") as sf:
                    cur_state = json.load(sf)
            except Exception:
                cur_state = {{}}

        cur_mmproj = cur_state.get("mmproj") or ""
        hot_match = llama_is_up() and cur_state.get("model") == model_name and (mode == "enhance" or cur_mmproj == mmproj_name)
        if hot_match:
            hot_hit = True
            if mode == "enhance":
                save_mmproj = cur_mmproj
            print("STAGE:inferring_hot", flush=True)
        else:
            stop_existing_llama()
            free_comfy_vram()
            keep_set = {{x for x in (model_name, mmproj_name) if x}}
            ensure_vlm_disk_space(keep_set, min_free_gb=20.0)
            llama_bin, lib_dirs = ensure_llama_cpp()
            model_path, mmproj_path = ensure_vlm_files()
            if not mmproj_path:
                save_mmproj = ""

            print("STAGE:starting_llama", flush=True)
            env = os.environ.copy()
            old_ld = env.get("LD_LIBRARY_PATH", "")
            parts = list(lib_dirs)
            if old_ld:
                parts.append(old_ld)
            env["LD_LIBRARY_PATH"] = ":".join(parts)

            cmd = [
                llama_bin,
                "-m", model_path,
                "--host", "127.0.0.1",
                "--port", str(PORT),
                "-ngl", "99",
                "-c", "8192",
                "--parallel", "1",
            ]
            if mmproj_path:
                cmd.extend(["--mmproj", mmproj_path])

            logf = open(LOG_PATH, "a", encoding="utf-8")
            proc = subprocess.Popen(
                cmd,
                env=env,
                stdin=subprocess.DEVNULL,
                stdout=logf,
                stderr=subprocess.STDOUT,
                start_new_session=True,
                close_fds=True,
            )
            deadline = time.time() + 240
            ready = False
            while time.time() < deadline:
                if proc.poll() is not None:
                    tail = open(LOG_PATH, errors="replace").read()[-1500:] if os.path.exists(LOG_PATH) else ""
                    raise RuntimeError(f"llama-server 启动即退出 (rc={{proc.returncode}}):\\n{{tail}}")
                if llama_is_up():
                    ready = True
                    break
                time.sleep(1.5)
            if not ready:
                tail = open(LOG_PATH, errors="replace").read()[-1500:] if os.path.exists(LOG_PATH) else ""
                raise RuntimeError(f"llama-server 启动超时:\\n{{tail}}")

            touch_state(model_name, save_mmproj, pid=proc.pid)
            start_watchdog()

        touch_state(model_name, save_mmproj)
        print("STAGE:inferring", flush=True)

        if mode == "enhance":
            messages = []
            if CFG.get("system_prompt"):
                messages.append({{"role": "system", "content": CFG["system_prompt"]}})
            messages.append({{"role": "user", "content": CFG.get("user_message") or ""}})
        else:
            with open(img_path, "rb") as f:
                b64 = base64.b64encode(f.read()).decode("ascii")
            ext = os.path.splitext(img_path)[1].lower()
            mime = "image/jpeg" if ext in (".jpg", ".jpeg") else "image/webp" if ext == ".webp" else "image/png"
            messages = [
                {{
                    "role": "user",
                    "content": [
                        {{"type": "image_url", "image_url": {{"url": f"data:{{mime}};base64,{{b64}}"}}}},
                        {{"type": "text", "text": CFG["instruction"]}},
                    ],
                }}
            ]

        payload = json.dumps(
            {{
                "model": model_name,
                "temperature": 0.5 if mode == "enhance" else 0.4,
                "max_tokens": int(CFG.get("max_tokens") or (1536 if mode == "enhance" else 1024)),
                "chat_template_kwargs": {{"enable_thinking": False}},
                "messages": messages,
            }},
            ensure_ascii=False,
        ).encode("utf-8")
        req = urllib.request.Request(
            f"http://127.0.0.1:{{PORT}}/v1/chat/completions",
            data=payload,
            headers={{"Content-Type": "application/json"}},
        )
        try:
            with OPENER.open(req, timeout=300) as r:
                resp = json.loads(r.read().decode("utf-8"))
        except urllib.error.HTTPError as e:
            body = e.read().decode("utf-8", errors="replace")
            raise RuntimeError(f"llama-server HTTP {{e.code}}: {{body}}")

        text = ((((resp.get("choices") or [{{}}])[0]).get("message") or {{}}).get("content") or "").strip()
        touch_state(model_name, save_mmproj)
        prefix = "ENHANCE_RESULT_JSON:" if mode == "enhance" else "REVERSE_RESULT_JSON:"
        print(prefix + json.dumps({{"text": text, "hot_hit": hot_hit}}, ensure_ascii=False), flush=True)
    finally:
        if img_path and os.path.exists(img_path):
            try:
                os.remove(img_path)
            except Exception:
                pass


main_remote()
'''


def _generate_remote_llama_reverse_script(
    model_asset: Dict[str, Any],
    mmproj_asset: Dict[str, Any],
    image_remote_path: str,
    instruction: str,
    has_gdrive_manifest: bool,
    has_hf_token: bool,
    idle_timeout_sec: int = LLAMA_IDLE_TIMEOUT_SEC,
    max_tokens: int = 0,
) -> str:
    return _generate_remote_llama_script(
        mode="reverse",
        model_asset=model_asset,
        mmproj_asset=mmproj_asset,
        image_remote_path=image_remote_path,
        instruction=instruction,
        system_prompt="",
        user_message="",
        has_gdrive_manifest=has_gdrive_manifest,
        has_hf_token=has_hf_token,
        idle_timeout_sec=idle_timeout_sec,
        max_tokens=max_tokens,
    )


def _generate_remote_llama_enhance_script(
    model_asset: Dict[str, Any],
    system_prompt: str,
    user_message: str,
    has_gdrive_manifest: bool,
    has_hf_token: bool,
    idle_timeout_sec: int = LLAMA_IDLE_TIMEOUT_SEC,
    max_tokens: int = 0,
) -> str:
    return _generate_remote_llama_script(
        mode="enhance",
        model_asset=model_asset,
        mmproj_asset=None,
        image_remote_path="",
        instruction="",
        system_prompt=system_prompt,
        user_message=user_message,
        has_gdrive_manifest=has_gdrive_manifest,
        has_hf_token=has_hf_token,
        idle_timeout_sec=idle_timeout_sec,
        max_tokens=max_tokens,
    )


def _resolve_colab_llama_assets(
    index_doc: Dict[str, Any],
    items: List[Tuple[str, Dict[str, Any]]],
    hub_dir: str,
    log_fp,
) -> Tuple[Dict[str, Dict[str, Any]], List[Dict[str, Any]], bool]:
    assets: Dict[str, Dict[str, Any]] = {}
    gdrive_assets: List[Dict[str, Any]] = []
    need_hf_token = False

    for key, res in items:
        cfn = res["canonical_filename"]
        url = res.get("remote_url") or ""
        gd = list(res.get("gdrive_paths") or [])
        qk = list(res.get("quark_paths") or [])
        if url:
            if res.get("requires_hf_token"):
                need_hf_token = True
            assets[key] = {
                "filename": cfn,
                "url": url,
                "size_bytes": int(res.get("size_bytes") or 0),
                "requires_hf_token": bool(res.get("requires_hf_token")),
                "gdrive_paths": gd,
            }
        elif gd:
            subdir = res.get("subdir") or "llm_vlm"
            gdrive_assets.append({"filename": cfn, "subdir": subdir, "gdrive_paths": gd, "size_bytes": int(res.get("size_bytes") or 0)})
            assets[key] = {
                "filename": cfn,
                "url": "",
                "size_bytes": int(res.get("size_bytes") or 0),
                "requires_hf_token": False,
                "gdrive_paths": gd,
            }
        elif qk:
            role_val = res.get("role") or "llm_vlm"
            target_rel = gdrive_target_rel_for_asset(role_val, res.get("family") or "", cfn)
            emit("stage", status="syncing_assets", label=f"自动零落盘迁移夸克组件 {cfn} → Google Drive…", pct=15)
            mig_res = _migrate_quark_to_gdrive_core(
                asset_id=res.get("id", ""),
                filename=cfn,
                quark_path=qk[0],
                target_rel=target_rel,
                size_bytes=int(res.get("size_bytes") or 0),
                hub_dir=hub_dir,
                emit_progress=False,
                log_fp=log_fp,
            )
            gdrive_assets.append({"filename": cfn, "subdir": res.get("subdir") or "llm_vlm", "gdrive_paths": [target_rel], "size_bytes": int(mig_res.get("size_bytes") or res.get("size_bytes") or 0)})
            assets[key] = {
                "filename": cfn,
                "url": "",
                "size_bytes": int(mig_res.get("size_bytes") or res.get("size_bytes") or 0),
                "requires_hf_token": False,
                "gdrive_paths": [target_rel],
            }
        else:
            raise RuntimeError(f"模型 {cfn} 缺少可用下载地址")

    return assets, gdrive_assets, need_hf_token


def _upload_llama_auth_artifacts(sess_name: str, need_hf_token: bool, gdrive_assets: List[Dict[str, Any]], log_fp) -> bool:
    if need_hf_token:
        tok_path = os.environ.get("HF_TOKEN_PATH", DEFAULT_HF_TOKEN_PATH)
        if not os.path.exists(tok_path):
            raise RuntimeError("当前模型需要 HuggingFace Token，但未找到 ~/.cache/huggingface/token")
        with open(tok_path, "r", encoding="utf-8") as tf_in:
            tok_val = tf_in.read().strip()
        if not tok_val:
            raise RuntimeError("~/.cache/huggingface/token 为空")
        with tempfile.NamedTemporaryFile("w", delete=False, encoding="utf-8") as tf:
            tf.write(tok_val)
            hf_local_tmp = tf.name
        os.chmod(hf_local_tmp, 0o600)
        try:
            _run_colab(["upload", "-s", sess_name, hf_local_tmp, "/tmp/.grock_hf_tok"], log_fp=log_fp, check=True, timeout=60, retries=2)
        finally:
            if os.path.exists(hf_local_tmp):
                os.remove(hf_local_tmp)

    gd_manifest_local = _build_gdrive_manifest_for_assets(gdrive_assets, log_fp) if gdrive_assets else None
    if gd_manifest_local:
        try:
            _run_colab(["upload", "-s", sess_name, gd_manifest_local, "/tmp/grock_gdrive_manifest.json"], log_fp=log_fp, check=True, timeout=60, retries=2)
        finally:
            if os.path.exists(gd_manifest_local):
                os.remove(gd_manifest_local)
    return bool(gd_manifest_local)


def cmd_colab_reverse_prompt(spec_path: str) -> None:
    with open(spec_path, "r", encoding="utf-8") as f:
        spec = json.load(f)

    image_path = str(spec.get("image_path") or "").strip()
    model_fn = str(spec.get("model") or "").strip() or DEFAULT_COLAB_VLM_MODEL
    instruction = str(spec.get("instruction") or "").strip()
    gpu_type = str(spec.get("gpu_type") or "L4").strip().upper()
    max_tokens = int(spec.get("max_tokens") or 0)
    preferred_session = str(spec.get("session_name") or "").strip()
    hub_dir = str(spec.get("asset_hub_dir") or "").strip() or DEFAULT_ASSET_HUB_DIR
    log_path = str(spec.get("log_path") or "").strip()

    if not image_path or not os.path.isfile(image_path):
        emit("error", message="待反推的本地图片不存在")
        sys.exit(1)
    if not instruction:
        emit("error", message="反推提示词指令不能为空")
        sys.exit(1)

    if log_path:
        os.makedirs(os.path.dirname(log_path), exist_ok=True)
    log_fp = open(log_path, "a", encoding="utf-8") if log_path else None

    try:
        index_doc = load_catalog_index(hub_dir)
        model_resolved = resolve_asset_source(index_doc, model_fn, fallback_subdir="llm_vlm")
        if not model_resolved:
            raise RuntimeError(f"未在资产库找到本地 VLM 模型: {model_fn}")
        mmproj_fn = pair_vlm_mmproj(model_resolved["canonical_filename"], index_doc)
        mmproj_resolved = resolve_asset_source(index_doc, mmproj_fn, fallback_subdir="llm_vlm")
        if not mmproj_resolved:
            raise RuntimeError(f"未在资产库找到匹配的视觉投影文件: {mmproj_fn}")

        vlm_assets, gdrive_assets, need_hf_token = _resolve_colab_llama_assets(
            index_doc, [("model", model_resolved), ("mmproj", mmproj_resolved)], hub_dir, log_fp
        )

        sess_name, actual_hw = _ensure_studio_session(gpu_type, preferred_session, log_fp)
        emit(
            "lease_update",
            session_name=sess_name,
            gpu_type=actual_hw or gpu_type,
            loaded_family="vlm_reverse",
            loaded_models=[vlm_assets["model"]["filename"], vlm_assets["mmproj"]["filename"]],
            status="busy",
        )

        has_gd = _upload_llama_auth_artifacts(sess_name, need_hf_token, gdrive_assets, log_fp)

        ext = os.path.splitext(image_path)[1].lower()
        if ext not in (".png", ".jpg", ".jpeg", ".webp"):
            ext = ".jpg"
        remote_img_path = f"/tmp/grock_rev_img{ext}"
        emit("stage", status="running", label="上传待反推图片至 Colab GPU…", pct=20)
        _run_colab(["upload", "-s", sess_name, image_path, remote_img_path], log_fp=log_fp, check=True, timeout=120, retries=2)

        remote_script = _generate_remote_llama_reverse_script(
            model_asset=vlm_assets["model"],
            mmproj_asset=vlm_assets["mmproj"],
            image_remote_path=remote_img_path,
            instruction=instruction,
            has_gdrive_manifest=has_gd,
            has_hf_token=need_hf_token,
            idle_timeout_sec=LLAMA_IDLE_TIMEOUT_SEC,
            max_tokens=max_tokens,
        )
        with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as sf:
            sf.write(remote_script)
            script_path = sf.name

        try:
            def _on_rev_line(line: str) -> None:
                if line == "STAGE:installing_llama":
                    emit("stage", status="running", label="准备 llama.cpp CUDA 引擎…", pct=30)
                elif line.startswith("STAGE:downloading_vlm:"):
                    dl_name = line.split(":", 2)[2]
                    emit("stage", status="running", label=f"aria2c 拉取 {dl_name}…", pct=48)
                elif line.startswith("STAGE:pruning_disk:"):
                    emit("stage", status="running", label=f"已清理旧权重释放 {line.split(':', 2)[2]} 磁盘…", pct=28)
                elif line.startswith("DOWNLOAD_PROGRESS:"):
                    lbl = _format_download_progress_label(line)
                    if lbl:
                        emit("stage", status="running", label=lbl, pct=52)
                elif line == "STAGE:starting_llama":
                    emit("stage", status="running", label=f"启动常驻 llama-server ({LLAMA_SERVER_PORT})…", pct=70)
                elif line == "STAGE:inferring_hot":
                    emit("stage", status="running", label="热驻留极速视觉反推中…", pct=82)
                elif line == "STAGE:inferring":
                    emit("stage", status="running", label="视觉分析中…", pct=88)

            lines = _run_colab_exec_streaming(
                sess_name,
                script_path,
                log_fp,
                on_line=_on_rev_line,
                overall_timeout=900,
                idle_timeout=300,
                retries=1,
            )
        finally:
            if os.path.exists(script_path):
                os.remove(script_path)

        res_line = ""
        for ln in lines:
            if ln.startswith("REVERSE_RESULT_JSON:"):
                res_line = ln.split(":", 1)[1]
        if not res_line:
            raise RuntimeError("Colab GPU 未返回反推结果")
        parsed = json.loads(res_line)
        cleaned = strip_thinking_tags(parsed.get("text") or "")
        if not cleaned:
            raise RuntimeError("本地视觉模型返回内容为空")

        hot_hit = bool(parsed.get("hot_hit"))
        emit(
            "reverse_result",
            prompt=cleaned,
            model=vlm_assets["model"]["filename"],
            mmproj=vlm_assets["mmproj"]["filename"],
            gpu_type=actual_hw or gpu_type,
            session_name=sess_name,
            hot_hit=hot_hit,
        )
        emit("done", hot_hit=hot_hit)
    except Exception as exc:
        emit("error", message=str(exc))
        sys.exit(1)
    finally:
        if log_fp is not None:
            log_fp.close()


def cmd_colab_enhance_prompt(spec_path: str) -> None:
    with open(spec_path, "r", encoding="utf-8") as f:
        spec = json.load(f)

    model_fn = str(spec.get("model") or "").strip() or DEFAULT_COLAB_VLM_MODEL
    system_prompt = str(spec.get("system_prompt") or "").strip()
    user_message = str(spec.get("user_message") or "").strip()
    gpu_type = str(spec.get("gpu_type") or "L4").strip().upper()
    max_tokens = int(spec.get("max_tokens") or 0)
    preferred_session = str(spec.get("session_name") or "").strip()
    hub_dir = str(spec.get("asset_hub_dir") or "").strip() or DEFAULT_ASSET_HUB_DIR
    log_path = str(spec.get("log_path") or "").strip()

    if not user_message:
        emit("error", message="待润色提示词不能为空")
        sys.exit(1)

    if log_path:
        os.makedirs(os.path.dirname(log_path), exist_ok=True)
    log_fp = open(log_path, "a", encoding="utf-8") if log_path else None

    try:
        index_doc = load_catalog_index(hub_dir)
        model_resolved = resolve_asset_source(index_doc, model_fn, fallback_subdir="llm_vlm")
        if not model_resolved:
            raise RuntimeError(f"未在资产库找到本地文本模型: {model_fn}")

        assets, gdrive_assets, need_hf_token = _resolve_colab_llama_assets(
            index_doc, [("model", model_resolved)], hub_dir, log_fp
        )

        sess_name, actual_hw = _ensure_studio_session(gpu_type, preferred_session, log_fp)
        emit(
            "lease_update",
            session_name=sess_name,
            gpu_type=actual_hw or gpu_type,
            loaded_family="vlm_reverse",
            loaded_models=[assets["model"]["filename"]],
            status="busy",
        )

        has_gd = _upload_llama_auth_artifacts(sess_name, need_hf_token, gdrive_assets, log_fp)

        remote_script = _generate_remote_llama_enhance_script(
            model_asset=assets["model"],
            system_prompt=system_prompt,
            user_message=user_message,
            has_gdrive_manifest=has_gd,
            has_hf_token=need_hf_token,
            idle_timeout_sec=LLAMA_IDLE_TIMEOUT_SEC,
            max_tokens=max_tokens,
        )
        with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as sf:
            sf.write(remote_script)
            script_path = sf.name

        try:
            def _on_enh_line(line: str) -> None:
                if line == "STAGE:installing_llama":
                    emit("stage", status="running", label="准备 llama.cpp CUDA 引擎…", pct=30)
                elif line.startswith("STAGE:downloading_vlm:"):
                    dl_name = line.split(":", 2)[2]
                    emit("stage", status="running", label=f"aria2c 拉取 {dl_name}…", pct=48)
                elif line.startswith("STAGE:pruning_disk:"):
                    emit("stage", status="running", label=f"已清理旧权重释放 {line.split(':', 2)[2]} 磁盘…", pct=28)
                elif line.startswith("DOWNLOAD_PROGRESS:"):
                    lbl = _format_download_progress_label(line)
                    if lbl:
                        emit("stage", status="running", label=lbl, pct=52)
                elif line == "STAGE:starting_llama":
                    emit("stage", status="running", label=f"启动常驻 llama-server ({LLAMA_SERVER_PORT})…", pct=70)
                elif line == "STAGE:inferring_hot":
                    emit("stage", status="running", label="热驻留极速润色中…", pct=82)
                elif line == "STAGE:inferring":
                    emit("stage", status="running", label="本地模型润色扩写中…", pct=88)

            lines = _run_colab_exec_streaming(
                sess_name,
                script_path,
                log_fp,
                on_line=_on_enh_line,
                overall_timeout=900,
                idle_timeout=300,
                retries=1,
            )
        finally:
            if os.path.exists(script_path):
                os.remove(script_path)

        res_line = ""
        for ln in lines:
            if ln.startswith("ENHANCE_RESULT_JSON:"):
                res_line = ln.split(":", 1)[1]
        if not res_line:
            raise RuntimeError("Colab GPU 未返回润色结果")
        parsed = json.loads(res_line)
        cleaned = strip_thinking_tags(parsed.get("text") or "")
        if not cleaned:
            raise RuntimeError("本地模型返回的润色内容为空")

        hot_hit = bool(parsed.get("hot_hit"))
        emit(
            "enhance_result",
            prompt=cleaned,
            model=assets["model"]["filename"],
            gpu_type=actual_hw or gpu_type,
            session_name=sess_name,
            hot_hit=hot_hit,
        )
        emit("done", hot_hit=hot_hit)
    except Exception as exc:
        emit("error", message=str(exc))
        sys.exit(1)
    finally:
        if log_fp is not None:
            log_fp.close()


def main() -> None:
    parser = argparse.ArgumentParser(description="Grock Studio execution runner")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_run = sub.add_parser("run", help="Execute a job from a JSON spec file")
    p_run.add_argument("--spec", required=True)

    sub.add_parser("gpu-sessions", help="List Colab sessions and CU usage")

    p_stop = sub.add_parser("gpu-stop", help="Stop a Studio-owned Colab session")
    p_stop.add_argument("--session", required=True)

    p_free = sub.add_parser("gpu-free", help="Call ComfyUI /free on a Studio session")
    p_free.add_argument("--session", required=True)

    p_rk = sub.add_parser("gpu-restart-kernel", help="Restart the Jupyter kernel on a Studio session")
    p_rk.add_argument("--session", required=True)

    p_arch = sub.add_parser("archive-quark", help="Upload output files to Quark Drive")
    p_arch.add_argument("--parent-fid", default="")
    p_arch.add_argument("files", nargs="+")

    p_mig = sub.add_parser("migrate-gdrive", help="Stream an asset from Quark/OpenList to Google Drive")
    p_mig.add_argument("--asset-id", default="")
    p_mig.add_argument("--filename", required=True)
    p_mig.add_argument("--quark-path", required=True)
    p_mig.add_argument("--target-rel", required=True)
    p_mig.add_argument("--size-bytes", type=int, default=0)
    p_mig.add_argument("--hub-dir", default=DEFAULT_ASSET_HUB_DIR)

    p_rev = sub.add_parser("reverse-prompt-colab", help="Run resident llama-server reverse prompt on Colab GPU")
    p_rev.add_argument("--spec", required=True)

    p_enh = sub.add_parser("enhance-prompt-colab", help="Run resident llama-server prompt enhancement on Colab GPU")
    p_enh.add_argument("--spec", required=True)

    args = parser.parse_args()
    if args.cmd == "run":
        with open(args.spec, "r", encoding="utf-8") as f:
            spec = json.load(f)
        engine = spec.get("engine") or (spec.get("recipe") or {}).get("engine")
        if engine == "bailian_bl":
            run_bailian_job(spec)
        elif engine == "colab_comfy":
            run_colab_job(spec)
        elif engine == "local_ffmpeg":
            run_local_ffmpeg_job(spec)
        else:
            emit("error", message=f"Unsupported engine: {engine}")
            sys.exit(2)
    elif args.cmd == "gpu-sessions":
        cmd_gpu_sessions()
    elif args.cmd == "gpu-stop":
        cmd_gpu_stop(args.session)
    elif args.cmd == "gpu-free":
        cmd_gpu_free(args.session)
    elif args.cmd == "gpu-restart-kernel":
        cmd_gpu_restart_kernel(args.session)
    elif args.cmd == "archive-quark":
        cmd_archive_quark(args.files, args.parent_fid)
    elif args.cmd == "migrate-gdrive":
        cmd_migrate_gdrive(args.asset_id, args.filename, args.quark_path, args.target_rel, args.size_bytes, args.hub_dir)
    elif args.cmd == "reverse-prompt-colab":
        cmd_colab_reverse_prompt(args.spec)
    elif args.cmd == "enhance-prompt-colab":
        cmd_colab_enhance_prompt(args.spec)


if __name__ == "__main__":
    main()
