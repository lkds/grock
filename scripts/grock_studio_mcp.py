#!/usr/bin/env python3
"""Zero-dependency stdio MCP (Model Context Protocol) server for Grock AI Studio.

Speaks JSON-RPC 2.0 over stdin/stdout (supporting both newline-delimited JSON and
Content-Length framing) and delegates all actions to grock_studio.py.
Never prints anything other than JSON-RPC frames to stdout.
"""

from __future__ import annotations

import json
import os
import sys
import traceback
from typing import Any, Dict, List, Optional, Tuple

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

import grock_studio as gs  # noqa: E402

SERVER_INFO = {
    "name": "grock-studio",
    "version": "1.0.0",
}

DEFAULT_PROTOCOL_VERSION = "2024-11-05"

TOOLS: List[Dict[str, Any]] = [
    {
        "name": "studio_status",
        "description": (
            "Query current AI Studio state: user-configured AI guardrails "
            "(aiApiEnabled, aiAllowPaidGpu, aiAllowPaygBailian, aiAllowColdStartGpu, "
            "aiMaxBatchPerJob, aiAllowedGpus), active Colab hot GPU leases & CU balance, "
            "and Bailian cloud channels. Always call this before submitting heavy jobs."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "refresh": {
                    "type": "boolean",
                    "description": "Refresh live Colab sessions from upstream (default false).",
                }
            },
        },
    },
    {
        "name": "studio_list_recipes",
        "description": (
            "List available Grock AI Studio image, video, audio & local FFmpeg recipes (Bailian cloud image/video, "
            "FLUX.3 Klein, F2K 9B, Krea2, Qwen-Image 2.1, Z-Image Turbo, MOSS-Image, MiniMax H3 "
            "Image/4K-8K Tiled Upscale/FL2VA/Ref2VA with extend continuation/audio clone/TriPRISM & H3 --dub, "
            "Viggle Remake swap/edit, MiniMax Music 3 AI song/audio, Ideogram 4.6, SCAIL-2 animate/replace, "
            "RelayVSR 2x/4x video upscale, SeedVR2/ESRGAN Upscale, Inpaint/Outpaint, WeVisOne Cutout, "
            "and local_video_tool FFmpeg trim/split_even/split_scene/merge)."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "category": {
                    "type": "string",
                    "description": "Optional filter: generate | edit | video | audio | tools",
                },
                "engine": {
                    "type": "string",
                    "description": "Optional filter: bailian_bl | colab_comfy | local_ffmpeg",
                },
            },
        },
    },
    {
        "name": "studio_get_recipe",
        "description": "Get full input schema, options, presets, and defaults for one Studio recipe.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "recipeId": {"type": "string", "description": "Recipe ID, e.g. colab_krea2_t2i"},
            },
            "required": ["recipeId"],
        },
    },
    {
        "name": "studio_list_assets",
        "description": (
            "Search compatible same-family models, LoRAs (with .metadata.json triggerWords), "
            "or upscalers from comfy-asset-hub catalog to avoid architecture mismatches."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "family": {
                    "type": "string",
                    "description": "Model family, e.g. krea2, qwen_image_2.1, z_image, moss_image, flux3, flux2_klein, minimax_h3, minimax_h3_video, scail2, relayvsr, ideogram_46",
                },
                "role": {
                    "type": "string",
                    "description": "Optional role filter: diffusion_model | lora | upscaler | text_encoder | vae | controlnet",
                },
                "search": {"type": "string", "description": "Substring query on filename, notes, or trigger words"},
                "limit": {"type": "integer", "description": "Max items to return (default 40)"},
            },
        },
    },
    {
        "name": "studio_upload_image",
        "description": "Upload a local PNG/JPG/WEBP image (<=20MB), MP3/WAV/FLAC/OGG/M4A/AAC/OPUS audio (<=50MB), or MP4/MOV/WEBM/MKV video (<=200MB) into Studio uploads storage and return its managed path.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "filePath": {"type": "string", "description": "Absolute local path to PNG/JPG/WEBP image, MP3/WAV/FLAC/OGG/M4A/OPUS audio, or MP4/MOV/WEBM/MKV video"},
            },
            "required": ["filePath"],
        },
    },
    {
        "name": "studio_submit_job",
        "description": (
            "Submit an AI Studio image, video, audio, or local FFmpeg job (supports bl_video_gen, colab_scail2_video, "
            "colab_minimax_h3_video, colab_minimax_h3_r2v, colab_viggle_remake, colab_minimax_h3_dub, "
            "colab_minimax_music3, local_video_tool, colab_minimax_h3_upscale, colab_relayvsr_upscale, and all image recipes). "
            "Jobs and outputs stream live into the user's Studio Gallery. "
            "Subject to Studio Settings AI guardrails: if 403/409 is returned, inspect rule/confirmFlag "
            "and ask the user before setting confirm* flags."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "recipeId": {"type": "string", "description": "Target recipe ID"},
                "prompt": {"type": "string", "description": "Positive prompt, music caption, or edit instruction"},
                "negativePrompt": {"type": "string", "description": "Optional negative prompt"},
                "presetId": {"type": "string", "description": "Optional recipe preset ID"},
                "images": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "Reference/base image paths (local paths auto-upload)",
                },
                "sourceImage": {"type": "string", "description": "Single input image or video first-frame image (auto-uploads)"},
                "endImage": {"type": "string", "description": "Optional last-frame image for MiniMax H3 / Bailian FL2V video (auto-uploads)"},
                "sourceVideo": {"type": "string", "description": "Input video path for RelayVSR, Viggle Remake, H3 dubbing, or local_video_tool (auto-uploads)"},
                "drivingVideo": {"type": "string", "description": "Driving motion video path for SCAIL-2 animate/replace (auto-uploads)"},
                "extendVideo": {"type": "string", "description": "Previous video clip to seamlessly extend in MiniMax H3 (auto-uploads)"},
                "referenceAudio": {"type": "string", "description": "Reference voice/soundtrack audio path for MiniMax H3 voice clone, forced sync, or H3 dub (auto-uploads)"},
                "videos": {
                    "type": "array",
                    "items": {"type": "string"},
                    "description": "Ordered video list for local_video_tool op='merge' (auto-uploads)",
                },
                "maskImage": {"type": "string", "description": "Black/white mask PNG path for hand_mask inpaint (auto-uploads)"},
                "maskPrompt": {"type": "string", "description": "Object description for auto_mask or cutout"},
                "loras": {
                    "type": "array",
                    "description": "LoRA list: strings 'name[:strength[:clip]]' or {name, strength, strength_clip}",
                    "items": {},
                },
                "diffusionModel": {"type": "string", "description": "Optional same-family diffusion model filename"},
                "ratio": {"type": "string", "description": "Aspect ratio token e.g. '3:4', '1:1', '9:16', '16:9', 'custom'"},
                "width": {"type": "integer", "description": "Custom width in px (32-aligned)"},
                "height": {"type": "integer", "description": "Custom height in px (32-aligned)"},
                "seed": {"type": "integer", "description": "Seed (-1 for random)"},
                "batch": {"type": "integer", "description": "Number of images (respects aiMaxBatchPerJob)"},
                "gpuType": {"type": "string", "description": "Colab GPU: L4, G4, T4, A100, H100"},
                "channelId": {"type": "string", "description": "Bailian channel ID (for bailian_bl engine)"},
                "confirmPaidGpu": {"type": "boolean", "description": "Only set true AFTER explicit user confirmation for A100/H100"},
                "confirmPayg": {"type": "boolean", "description": "Only set true AFTER explicit user confirmation for PAYG Bailian"},
                "confirmColdStart": {"type": "boolean", "description": "Only set true AFTER explicit user confirmation to cold-start GPU"},
                "extraParams": {"type": "object", "description": "Additional recipe-specific parameters (runtime_backend='auto'|'tela'|'comfyui', tela_spark, tela_spectral, denoise, steps, cfg, scale, edit_mode, cutout_mode, upscale_engine, pad_left/right/top/bottom, etc.)"},
                "wait": {"type": "boolean", "description": "Wait for job completion (default false; async jobs still appear live in gallery)"},
                "waitTimeoutSec": {"type": "number", "description": "Max seconds to wait if wait=true (default 600)"},
            },
            "required": ["recipeId"],
        },
    },
    {
        "name": "studio_get_job",
        "description": "Get job progress/status and any generated outputs; optionally wait until terminal status.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "jobId": {"type": "string"},
                "wait": {"type": "boolean", "description": "Wait for completion"},
                "waitTimeoutSec": {"type": "number", "description": "Wait timeout seconds (default 600)"},
            },
            "required": ["jobId"],
        },
    },
    {
        "name": "studio_cancel_job",
        "description": "Cancel a queued or running Studio job.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "jobId": {"type": "string"},
            },
            "required": ["jobId"],
        },
    },
    {
        "name": "studio_list_outputs",
        "description": "List generated gallery outputs with localPath, dimensions, seed, recipe metadata, and Quark status.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "limit": {"type": "integer", "description": "Max outputs to return (default 20)"},
                "offset": {"type": "integer"},
                "jobId": {"type": "string", "description": "Filter by exact job ID"},
                "engine": {"type": "string"},
                "recipeId": {"type": "string"},
            },
        },
    },
    {
        "name": "studio_copilot_prompt",
        "description": "Reverse-engineer a prompt from an image (mode='reverse') or enhance/translate a prompt (mode='enhance').",
        "inputSchema": {
            "type": "object",
            "properties": {
                "mode": {"type": "string", "enum": ["reverse", "enhance"]},
                "imagePath": {"type": "string", "description": "Required when mode='reverse' (auto-uploads local paths)"},
                "prompt": {"type": "string", "description": "Required when mode='enhance'"},
                "channelId": {"type": "string", "description": "Optional provider ID or 'colab_gpu'"},
                "model": {"type": "string"},
                "style": {
                    "type": "string",
                    "description": "Hot-loaded prompt template ID (inspect live options via GET /api/studio/copilot/styles or `grock_studio.py styles`). Builtins — Reverse: zh_natural|en_natural|en_tags; Enhance: zh_rich|en_natural|detail_light|concise|h3_video|h3_ref2va.",
                },
                "extra": {"type": "string"},
                "recipeHint": {"type": "string"},
                "gpuType": {"type": "string"},
            },
            "required": ["mode"],
        },
    },
    {
        "name": "studio_view_image",
        "description": (
            "Visually inspect a generated Studio image/video or inspect audio metadata (returns compressed image pixels, "
            "a 2x2 4-frame JPEG storyboard for MP4/MOV/WEBM/MKV videos, or duration/sampleRate/codec metadata for MP3/WAV/FLAC audio). "
            "Pass jobId (prefers contact_sheet when multi-image unless preferContactSheet=false), outputId, or localPath; "
            "omit all to inspect the latest gallery output."
        ),
        "inputSchema": {
            "type": "object",
            "properties": {
                "jobId": {"type": "string", "description": "Inspect output of this Studio job ID"},
                "outputId": {"type": "string", "description": "Inspect a specific Studio output ID"},
                "localPath": {"type": "string", "description": "Inspect an explicit local PNG/JPG/WEBP or MP4/MOV/WEBM/MKV path"},
                "index": {"type": "integer", "description": "0-based output index when jobId has multiple images (default 0)"},
                "preferContactSheet": {"type": "boolean", "description": "Prefer contact_sheet grid when inspecting index 0 of a batch job (default true)"},
                "maxSize": {"type": "integer", "description": "Longest edge px (256-2048, default 1024)"},
            },
        },
    },
    {
        "name": "studio_import_workflow",
        "description": "Inspect a ComfyUI API JSON or PNG embedded workflow, extract params & missing assets, and optionally save as custom recipe.",
        "inputSchema": {
            "type": "object",
            "properties": {
                "workflowJson": {"type": "string"},
                "filePath": {"type": "string", "description": "Local .json or .png file path"},
                "imagePath": {"type": "string", "description": "Local or Studio PNG path"},
                "name": {"type": "string"},
                "family": {"type": "string"},
                "save": {"type": "boolean", "description": "Persist draftRecipe into Studio recipes"},
            },
        },
    },
]


def _dispatch_tool(name: str, args: Dict[str, Any]) -> Any:
    if name == "studio_status":
        return gs.get_status(refresh=bool(args.get("refresh", False)))
    if name == "studio_list_recipes":
        return {
            "recipes": gs.list_recipes(
                category=str(args.get("category") or ""),
                engine=str(args.get("engine") or ""),
            )
        }
    if name == "studio_get_recipe":
        return {"recipe": gs.get_recipe(str(args.get("recipeId") or ""))}
    if name == "studio_list_assets":
        return gs.list_assets(
            family=str(args.get("family") or ""),
            role=str(args.get("role") or ""),
            search=str(args.get("search") or ""),
            limit=int(args.get("limit") or 40),
        )
    if name == "studio_upload_image":
        return gs.upload_image(str(args.get("filePath") or ""))
    if name == "studio_submit_job":
        return gs.submit_job(
            recipe_id=str(args.get("recipeId") or ""),
            prompt=args.get("prompt"),
            negative_prompt=args.get("negativePrompt"),
            preset_id=str(args.get("presetId") or ""),
            images=args.get("images"),
            source_image=args.get("sourceImage"),
            end_image=args.get("endImage"),
            source_video=args.get("sourceVideo"),
            driving_video=args.get("drivingVideo"),
            extend_video=args.get("extendVideo"),
            reference_audio=args.get("referenceAudio"),
            videos=args.get("videos"),
            mask_image=args.get("maskImage"),
            mask_prompt=args.get("maskPrompt"),
            loras=args.get("loras"),
            diffusion_model=args.get("diffusionModel"),
            ratio=args.get("ratio"),
            width=args.get("width"),
            height=args.get("height"),
            seed=args.get("seed"),
            batch=args.get("batch"),
            gpu_type=str(args.get("gpuType") or ""),
            channel_id=str(args.get("channelId") or ""),
            confirm_paid_gpu=bool(args.get("confirmPaidGpu", False)),
            confirm_payg=bool(args.get("confirmPayg", False)),
            confirm_cold_start=bool(args.get("confirmColdStart", False)),
            extra_params=args.get("extraParams"),
            wait=bool(args.get("wait", False)),
            wait_timeout_sec=float(args.get("waitTimeoutSec") or 600.0),
        )
    if name == "studio_get_job":
        jid = str(args.get("jobId") or "")
        if args.get("wait"):
            return gs.wait_job(jid, timeout=float(args.get("waitTimeoutSec") or 600.0))
        return gs.get_job(jid)
    if name == "studio_cancel_job":
        return gs.cancel_job(str(args.get("jobId") or ""))
    if name == "studio_list_outputs":
        return gs.list_outputs(
            limit=int(args.get("limit") or 20),
            offset=int(args.get("offset") or 0),
            job_id=str(args.get("jobId") or ""),
            engine=str(args.get("engine") or ""),
            recipe_id=str(args.get("recipeId") or ""),
        )
    if name == "studio_copilot_prompt":
        mode = str(args.get("mode") or "").strip().lower()
        if mode == "reverse":
            return gs.reverse_prompt(
                image_path=str(args.get("imagePath") or ""),
                channel_id=str(args.get("channelId") or ""),
                model=str(args.get("model") or ""),
                style=str(args.get("style") or ""),
                extra=str(args.get("extra") or ""),
                gpu_type=str(args.get("gpuType") or ""),
            )
        if mode == "enhance":
            return gs.enhance_prompt(
                prompt=str(args.get("prompt") or ""),
                channel_id=str(args.get("channelId") or ""),
                model=str(args.get("model") or ""),
                style=str(args.get("style") or ""),
                extra=str(args.get("extra") or ""),
                recipe_hint=str(args.get("recipeHint") or ""),
                gpu_type=str(args.get("gpuType") or ""),
            )
        raise gs.StudioAPIError(400, {}, f"未知 mode '{mode}'，仅支持 reverse 或 enhance")
    if name == "studio_import_workflow":
        return gs.import_workflow(
            workflow_json=str(args.get("workflowJson") or ""),
            file_path=str(args.get("filePath") or ""),
            image_path=str(args.get("imagePath") or ""),
            name=str(args.get("name") or ""),
            family=str(args.get("family") or ""),
            save=bool(args.get("save", False)),
        )
    if name == "studio_view_image":
        return gs.view_image(
            output_id=str(args.get("outputId") or ""),
            job_id=str(args.get("jobId") or ""),
            local_path=str(args.get("localPath") or ""),
            index=int(args.get("index") or 0),
            prefer_contact_sheet=bool(args.get("preferContactSheet", True)),
            max_size=int(args.get("maxSize") or 1024),
        )
    raise ValueError(f"Unknown tool: {name}")


def _read_message(stream: Any) -> Tuple[Optional[Dict[str, Any]], bool]:
    """Read one JSON-RPC message (auto-detecting Content-Length vs newline-delimited framing)."""
    while True:
        line = stream.readline()
        if not line:
            return None, False
        stripped = line.strip()
        if not stripped:
            continue
        if stripped.lower().startswith(b"content-length:"):
            length = int(stripped.split(b":", 1)[1].strip())
            while True:
                hdr = stream.readline()
                if not hdr or hdr in (b"\r\n", b"\n"):
                    break
            body = stream.read(length)
            if not body:
                return None, True
            return json.loads(body.decode("utf-8")), True
        return json.loads(stripped.decode("utf-8")), False


def _write_message(stream: Any, msg: Dict[str, Any], use_content_length: bool) -> None:
    payload = json.dumps(msg, ensure_ascii=False).encode("utf-8")
    if use_content_length:
        header = f"Content-Length: {len(payload)}\r\n\r\n".encode("ascii")
        stream.write(header)
        stream.write(payload)
    else:
        stream.write(payload + b"\n")
    stream.flush()


def handle_rpc_request(req: Dict[str, Any]) -> Optional[Dict[str, Any]]:
    req_id = req.get("id")
    method = str(req.get("method") or "")
    params = req.get("params") if isinstance(req.get("params"), dict) else {}

    # Notifications have no id -> no response emitted
    if req_id is None:
        return None

    if method == "initialize":
        client_proto = str(params.get("protocolVersion") or DEFAULT_PROTOCOL_VERSION)
        return {
            "jsonrpc": "2.0",
            "id": req_id,
            "result": {
                "protocolVersion": client_proto,
                "capabilities": {"tools": {"listChanged": False}},
                "serverInfo": SERVER_INFO,
            },
        }
    if method == "ping":
        return {"jsonrpc": "2.0", "id": req_id, "result": {}}
    if method == "tools/list":
        return {"jsonrpc": "2.0", "id": req_id, "result": {"tools": TOOLS}}
    if method == "tools/call":
        tname = str(params.get("name") or "")
        targs = params.get("arguments") if isinstance(params.get("arguments"), dict) else {}
        try:
            res = _dispatch_tool(tname, targs)
            if tname == "studio_view_image" and isinstance(res, dict):
                meta = dict(res)
                b64_data = str(meta.pop("dataBase64", "") or "")
                mime_type = str(meta.get("mimeType") or "image/jpeg")
                content: List[Dict[str, Any]] = [
                    {"type": "text", "text": json.dumps(meta, ensure_ascii=False, indent=2)}
                ]
                if b64_data:
                    content.append({"type": "image", "data": b64_data, "mimeType": mime_type})
                return {
                    "jsonrpc": "2.0",
                    "id": req_id,
                    "result": {
                        "content": content,
                        "isError": False,
                    },
                }
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "content": [{"type": "text", "text": json.dumps(res, ensure_ascii=False, indent=2)}],
                    "isError": False,
                },
            }
        except gs.StudioAPIError as e:
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "content": [{"type": "text", "text": json.dumps(e.to_dict(), ensure_ascii=False, indent=2)}],
                    "isError": True,
                },
            }
        except Exception as e:
            sys.stderr.write(f"[grock-studio-mcp] tool {tname} failed: {traceback.format_exc()}\n")
            return {
                "jsonrpc": "2.0",
                "id": req_id,
                "result": {
                    "content": [{"type": "text", "text": json.dumps({"error": str(e)}, ensure_ascii=False)}],
                    "isError": True,
                },
            }
    return {
        "jsonrpc": "2.0",
        "id": req_id,
        "error": {"code": -32601, "message": f"Method not found: {method}"},
    }


def main() -> int:
    in_stream = sys.stdin.buffer
    out_stream = sys.stdout.buffer
    framed_mode = False
    while True:
        try:
            msg, was_framed = _read_message(in_stream)
        except Exception as e:
            sys.stderr.write(f"[grock-studio-mcp] parse error: {e}\n")
            continue
        if msg is None:
            break
        if was_framed:
            framed_mode = True
        try:
            resp = handle_rpc_request(msg)
        except Exception:
            sys.stderr.write(traceback.format_exc() + "\n")
            resp = None
        if resp is not None:
            _write_message(out_stream, resp, framed_mode)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
