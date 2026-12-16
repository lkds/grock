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

ROLE_TO_SUBDIR = {
    "diffusion_model": "diffusion_models",
    "checkpoint": "checkpoints",
    "lora": "loras",
    "text_encoder": "text_encoders",
    "vae": "vae",
    "llm_vlm": "text_encoders",
    "upscaler": "upscale_models",
    "upscaler_diffusion": "upscale_models",
}

NODE_ASSET_FIELDS = (
    ("UNETLoader", "unet_name", "diffusion_models"),
    ("CheckpointLoaderSimple", "ckpt_name", "checkpoints"),
    ("CLIPLoader", "clip_name", "text_encoders"),
    ("DualCLIPLoader", "clip_name1", "text_encoders"),
    ("DualCLIPLoader", "clip_name2", "text_encoders"),
    ("VAELoader", "vae_name", "vae"),
    ("LoraLoaderModelOnly", "lora_name", "loras"),
    ("LoraLoader", "lora_name", "loras"),
    ("UpscaleModelLoader", "model_name", "upscale_models"),
)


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
    fn = (filename or "").strip()
    if not fn:
        return None
    fn_lower = fn.lower()

    matched_model = None
    for m in index_doc.get("models", []):
        if m.get("canonical_filename") == fn or fn in (m.get("aliases") or []):
            matched_model = m
            break
    if matched_model is None:
        for m in index_doc.get("models", []):
            cf = (m.get("canonical_filename") or "").lower()
            aliases = [a.lower() for a in (m.get("aliases") or [])]
            if cf == fn_lower or fn_lower in aliases:
                matched_model = m
                break

    dl_sources = index_doc.get("download_sources") or {}
    dl_hit = dl_sources.get(fn)
    if dl_hit is None:
        for k, v in dl_sources.items():
            if k.lower() == fn_lower:
                dl_hit = v
                break

    if matched_model is None and dl_hit is None:
        return None

    m = matched_model or {}
    sources = m.get("sources") or {}
    role = m.get("role") or (dl_hit or {}).get("role") or "model_other"
    subdir = (dl_hit or {}).get("subdir") or ROLE_TO_SUBDIR.get(role, "") or fallback_subdir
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


def _resolve_dimensions(recipe: Dict[str, Any], params: Dict[str, Any]) -> Tuple[int, int]:
    if params.get("width") and params.get("height"):
        return int(params["width"]), int(params["height"])
    ratio = str(params.get("ratio") or "").strip()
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


def _rewire_node_ref(graph: Dict[str, Any], old_ref: Any, new_ref: Any, skip_nodes: set) -> None:
    if old_ref == new_ref:
        return
    for nid, node in graph.items():
        if nid in skip_nodes or not isinstance(node, dict):
            continue
        inputs = node.get("inputs")
        if not isinstance(inputs, dict):
            continue
        for k, v in list(inputs.items()):
            if v == old_ref:
                inputs[k] = list(new_ref) if isinstance(new_ref, (list, tuple)) else new_ref


def compile_comfy_graph(
    recipe: Dict[str, Any],
    user_params: Dict[str, Any],
    seed: int,
    prefix: str,
    remote_images: Optional[List[str]] = None,
) -> Dict[str, Any]:
    comfy_cfg = recipe.get("comfy") or {}
    graph = copy.deepcopy(comfy_cfg.get("graph") or {})
    if not graph:
        raise ValueError(f"Recipe {recipe.get('id')} has empty comfy.graph")

    merged = _input_defaults(recipe)
    for k, v in (user_params or {}).items():
        if v is not None:
            merged[k] = v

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

    macros = comfy_cfg.get("macros") or {}

    # 1. Conditional branches (prune inactive nodes, patch active nodes)
    for cond in macros.get("conditional") or []:
        pname = cond.get("param")
        flag = bool(merged.get(pname, False))
        branch = (cond.get("if_true") if flag else cond.get("if_false")) or {}
        for nid in branch.get("remove_nodes") or []:
            graph.pop(str(nid), None)
        for nid, patch in (branch.get("patch_nodes") or {}).items():
            snid = str(nid)
            if snid not in graph:
                continue
            p_in = patch.get("inputs") or {}
            graph[snid].setdefault("inputs", {}).update(copy.deepcopy(p_in))

    # 2. Image list macro (LoadImage + ImageScaleToTotalPixels)
    img_macro = macros.get("image_list")
    if img_macro:
        imgs = list(remote_images or [])
        target_node = str(img_macro.get("target_node", ""))
        if target_node in graph and imgs:
            nid_cursor = int(img_macro.get("node_id_start", 200))
            prefix_key = str(img_macro.get("input_prefix", "images.image_"))
            start_idx = int(img_macro.get("start_index", 1))
            megapixels = float(img_macro.get("megapixels", 1.0))
            res_steps = int(img_macro.get("resolution_steps", 32))
            for i, img_name in enumerate(imgs):
                load_id = str(nid_cursor)
                scale_id = str(nid_cursor + 1)
                nid_cursor += 2
                graph[load_id] = {
                    "class_type": "LoadImage",
                    "inputs": {"image": img_name},
                }
                graph[scale_id] = {
                    "class_type": "ImageScaleToTotalPixels",
                    "inputs": {
                        "image": [load_id, 0],
                        "upscale_method": "lanczos",
                        "megapixels": megapixels,
                        "resolution_steps": res_steps,
                    },
                }
                graph[target_node].setdefault("inputs", {})[f"{prefix_key}{start_idx + i}"] = [scale_id, 0]

    # 3. LoRA chain macro (splices LoraLoaderModelOnly nodes from base_ref)
    lora_macro = macros.get("lora_chain")
    if lora_macro:
        param_key = str(lora_macro.get("param", "loras"))
        loras_raw = merged.get(param_key) or []
        base_ref = list(lora_macro.get("base_ref") or ["1", 0])
        nid_cursor = int(lora_macro.get("node_id_start", 100))
        cur_ref = list(base_ref)
        created_lora_ids = set()
        for item in loras_raw:
            if not isinstance(item, dict):
                continue
            lname = str(item.get("name") or "").strip()
            if not lname:
                continue
            strength = float(item.get("strength", 1.0))
            lid = str(nid_cursor)
            nid_cursor += 1
            created_lora_ids.add(lid)
            graph[lid] = {
                "class_type": "LoraLoaderModelOnly",
                "inputs": {
                    "model": list(cur_ref),
                    "lora_name": lname,
                    "strength_model": strength,
                },
            }
            cur_ref = [lid, 0]
        if cur_ref != base_ref:
            _rewire_node_ref(graph, base_ref, cur_ref, created_lora_ids)

    # 4. Substitute scalar placeholders across all nodes
    graph = _subst_placeholders(graph, vars_map)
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

    cmd.extend(["--output", "json", "--out-dir", out_dir, "--out-prefix", prefix])

    meta = {
        "engine": "bailian_bl",
        "recipeId": recipe.get("id"),
        "recipeName": recipe.get("name"),
        "channelId": channel_id,
        "channelLabel": channel.get("label") or channel_id,
        "model": merged.get("model") if merged.get("model") not in (None, "", "auto_default") else (channel.get("defaultImageModel") or "channel_default"),
        "prompt": merged.get("prompt", ""),
        "negativePrompt": merged.get("negative_prompt", ""),
        "size": merged.get("size", ""),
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
    seed_val = meta.get("seed", -1)
    try:
        seed_int = int(seed_val)
    except Exception:
        seed_int = -1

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
    scan_roots = [MODELS_DIR, "/content/vlm_models"]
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
    exts = (".safetensors", ".gguf", ".ckpt", ".pt", ".bin")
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
ensure_disk_space(collect_boot_keep_names(), min_free_gb=25.0)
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


def _generate_remote_prompt_script(prompt_dict: Dict[str, Any], total_steps: int) -> str:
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
hist = None
while time.time() - t0 < 900:
    with urllib.request.urlopen(f"{{COMFY}}/history/{{pid}}", timeout=15) as r:
        h = json.loads(r.read().decode("utf-8"))
    if pid in h:
        hist = h[pid]
        break
    time.sleep(0.5)

if hist is None:
    raise TimeoutError(f"Timeout waiting for ComfyUI prompt {{pid}}")

st = hist.get("status") or {{}}
if st.get("status_str") != "success":
    raise RuntimeError("ComfyUI execution failed: " + json.dumps(st, ensure_ascii=False))

outputs = hist.get("outputs") or {{}}
saved = []
for node_id, node_out in outputs.items():
    for im in node_out.get("images") or []:
        if im.get("type") == "output" and im.get("filename"):
            sub = im.get("subfolder") or ""
            rel = os.path.join(sub, im["filename"]) if sub else im["filename"]
            saved.append(rel)

if not saved:
    raise RuntimeError("ComfyUI finished without output images")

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

    try:
        defaults = _input_defaults(recipe)
        merged = dict(defaults)
        for k, v in params.items():
            if v is not None:
                merged[k] = v

        batch = max(1, min(4, int(merged.get("batch", 1) or 1)))
        base_seed_raw = merged.get("seed", -1)
        try:
            base_seed = int(base_seed_raw)
        except Exception:
            base_seed = -1

        local_ref_images = [str(p) for p in (merged.get("images") or []) if str(p).strip()]
        remote_image_names = [f"studio_ref_{idx}_{os.path.basename(p)}" for idx, p in enumerate(local_ref_images, start=1)]

        # Dry-compile sample graph to resolve every required model & LoRA cleanly before booting GPU
        sample_graph = compile_comfy_graph(recipe, params, 42, prefix, remote_image_names)
        req_assets = extract_required_assets(sample_graph)
        index_doc = load_catalog_index(hub_dir)

        tier1_assets: List[Dict[str, Any]] = []
        tier2_assets: List[Dict[str, Any]] = []
        tier3_assets: List[Dict[str, Any]] = []
        need_hf_token = False

        for item in req_assets:
            fn, subdir = item["filename"], item["subdir"]
            resolved = resolve_asset_source(index_doc, fn, fallback_subdir=subdir)
            if not resolved:
                raise RuntimeError(f"在资产库中未找到模型 {fn}，无法定位下载地址")
            pref = resolved["preferred_source"]
            if pref == "tier1_url" and resolved["remote_url"]:
                if resolved["requires_hf_token"]:
                    need_hf_token = True
                tier1_assets.append(
                    {
                        "filename": fn,
                        "subdir": resolved["subdir"] or subdir,
                        "url": resolved["remote_url"],
                        "size_bytes": resolved["size_bytes"],
                        "requires_hf_token": resolved["requires_hf_token"],
                    }
                )
            elif resolved["gdrive_paths"]:
                tier2_assets.append(
                    {
                        "filename": fn,
                        "subdir": resolved["subdir"] or subdir,
                        "gdrive_paths": resolved["gdrive_paths"],
                        "size_bytes": resolved["size_bytes"],
                    }
                )
            elif resolved["quark_paths"]:
                target_rel = gdrive_target_rel_for_asset(
                    resolved.get("role", ""),
                    resolved.get("family", ""),
                    resolved.get("canonical_filename") or fn,
                )
                emit("stage", status="syncing_assets", label=f"自动零落盘迁移夸克模型 {fn} → Google Drive…", pct=18)
                mig_res = _migrate_quark_to_gdrive_core(
                    asset_id=resolved.get("id", ""),
                    filename=resolved.get("canonical_filename") or fn,
                    quark_path=resolved["quark_paths"][0],
                    target_rel=target_rel,
                    size_bytes=int(resolved.get("size_bytes") or 0),
                    hub_dir=hub_dir,
                    emit_progress=False,
                    log_fp=log_fp,
                )
                tier2_assets.append(
                    {
                        "filename": fn,
                        "subdir": resolved["subdir"] or subdir,
                        "gdrive_paths": [target_rel],
                        "size_bytes": int(mig_res.get("size_bytes") or resolved.get("size_bytes") or 0),
                    }
                )
            else:
                raise RuntimeError(f"模型 {fn} 缺少可用下载来源")

        sess_name, actual_hw = _ensure_studio_session(gpu_type, preferred_session, log_fp)
        family = str(recipe.get("family") or "")
        emit(
            "lease_update",
            session_name=sess_name,
            gpu_type=actual_hw or gpu_type,
            loaded_family=prev_family,
            status="busy",
        )

        # Prepare optional short-lived HF token file & GDrive manifest
        hf_local_tmp = None
        if need_hf_token:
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

        # Upload small Tier 3 assets to /tmp staging first so git clone ComfyUI never collides
        if tier3_assets:
            emit("stage", status="syncing_assets", label=f"上传 {len(tier3_assets)} 个小体积 LoRA 至 Colab…", pct=20)
            for idx_t3, t3 in enumerate(tier3_assets):
                tmp_dst = f"/tmp/grock_t3_{idx_t3}.bin"
                t3["tmp_path"] = tmp_dst
                _run_colab(["upload", "-s", sess_name, t3["local_mount_path"], tmp_dst], log_fp=log_fp, check=True, timeout=300, retries=2)

        unload_before = bool(prev_family and family and prev_family != family)
        boot_code = _generate_remote_bootstrap_script(
            custom_nodes=list(recipe.get("customNodes") or recipe.get("custom_nodes") or []),
            tier1_assets=tier1_assets,
            tier3_assets=tier3_assets,
            has_gdrive_manifest=bool(gd_manifest_local),
            has_hf_token=need_hf_token,
            unload_before=unload_before,
            required_node_types=extract_required_node_types(sample_graph),
        )
        emit("stage", status="syncing_assets", label="准备 ComfyUI 与模型权重…", pct=25)
        with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as bf:
            bf.write(boot_code)
            boot_path = bf.name
        try:
            def _on_boot_line(line: str) -> None:
                if line == "STAGE:syncing_assets":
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

            _run_colab_exec_streaming(sess_name, boot_path, log_fp, on_line=_on_boot_line, overall_timeout=1800, idle_timeout=300, retries=1)
        finally:
            if os.path.exists(boot_path):
                os.remove(boot_path)

        # Upload reference images into /content/ComfyUI/input/
        for idx, local_p in enumerate(local_ref_images):
            if not os.path.exists(local_p):
                raise RuntimeError(f"参考图不存在: {local_p}")
            _run_colab(["upload", "-s", sess_name, local_p, f"/content/ComfyUI/input/{remote_image_names[idx]}"], log_fp=log_fp, check=True, timeout=120, retries=2)

        emit(
            "lease_update",
            session_name=sess_name,
            gpu_type=actual_hw or gpu_type,
            loaded_family=family,
            loaded_models=[x["filename"] for x in req_assets],
            status="busy",
        )

        # Stream-as-you-generate batch execution
        downloaded_images: List[str] = []
        total_steps = int(merged.get("steps") or 8)
        for i in range(batch):
            seed_i = (base_seed + i) if base_seed >= 0 else random.SystemRandom().randint(1, 2**53 - 1)
            pct = 60 + int((i / max(1, batch)) * 35)
            emit("stage", status="running", label=f"正在出图 ({i + 1}/{batch})…", pct=pct)
            prompt_graph = compile_comfy_graph(recipe, params, seed_i, f"{prefix}_{i+1:02d}", remote_image_names)
            run_code = _generate_remote_prompt_script(prompt_graph, total_steps=total_steps)
            with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as rf:
                rf.write(run_code)
                run_path = rf.name
            t_img = time.time()
            try:
                lines = _run_colab_exec_streaming(sess_name, run_path, log_fp, overall_timeout=420, idle_timeout=240, retries=2)
            finally:
                if os.path.exists(run_path):
                    os.remove(run_path)

            elapsed_i = round(time.time() - t_img, 2)
            out_rels = [ln.split("OUTPUT_FILE:", 1)[1].strip() for ln in lines if ln.startswith("OUTPUT_FILE:")]
            if not out_rels:
                raise RuntimeError(f"第 {i + 1} 张未获取到输出文件名")

            for rel in out_rels:
                local_name = f"{prefix}_{i+1:02d}_{os.path.basename(rel)}"
                local_dst = os.path.join(out_dir, local_name)
                _run_colab(["download", "-s", sess_name, f"/content/ComfyUI/output/{rel}", local_dst], log_fp=log_fp, check=True, timeout=120, retries=2)
                downloaded_images.append(local_dst)
                w, h = get_image_size(local_dst)
                sz = os.path.getsize(local_dst)
                meta = {
                    "engine": "colab_comfy",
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
                emit(
                    "output_ready",
                    seq=len(downloaded_images),
                    kind="image",
                    local_path=local_dst,
                    filename=local_name,
                    width=w,
                    height=h,
                    size_bytes=sz,
                    elapsed_sec=elapsed_i,
                    seed=seed_i,
                    meta=meta,
                )

        if len(downloaded_images) >= 2:
            sheet_path = os.path.join(out_dir, "contact_sheet.jpg")
            res = make_contact_sheet(downloaded_images, sheet_path)
            if res:
                sw, sh, ssz = res
                emit(
                    "output_ready",
                    seq=len(downloaded_images) + 1,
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
                        "recipeId": recipe.get("id"),
                        "recipeName": recipe.get("name"),
                        "family": family,
                        "count": len(downloaded_images),
                    },
                )

        emit("done", outputs_count=len(downloaded_images))
    except Exception as exc:
        emit("error", message=str(exc))
        sys.exit(1)
    finally:
        if log_fp is not None:
            log_fp.close()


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
    exts = (".safetensors", ".gguf", ".ckpt", ".pt", ".bin")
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
                "max_tokens": 1024,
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
    )


def _generate_remote_llama_enhance_script(
    model_asset: Dict[str, Any],
    system_prompt: str,
    user_message: str,
    has_gdrive_manifest: bool,
    has_hf_token: bool,
    idle_timeout_sec: int = LLAMA_IDLE_TIMEOUT_SEC,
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
