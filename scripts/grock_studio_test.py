#!/usr/bin/env python3
"""Unit tests for grock_studio.py (CLI/lib) and grock_studio_mcp.py (stdio MCP server)."""

from __future__ import annotations

import json
import os
import subprocess
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, Dict, List

SCRIPTS_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, SCRIPTS_DIR)

import grock_studio as gs  # noqa: E402


class MockStudioHandler(BaseHTTPRequestHandler):
    server_version = "MockStudio/1.0"

    def log_message(self, format: str, *args: Any) -> None:
        return

    def _send_json(self, code: int, obj: Any) -> None:
        raw = json.dumps(obj, ensure_ascii=False).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self) -> None:
        state = self.server.state  # type: ignore[attr-defined]
        state["headers_seen"].append((self.command, self.path, self.headers.get("X-Grock-Caller", "")))
        path = self.path.split("?", 1)[0]
        if path == "/api/studio/settings":
            self._send_json(200, {"settings": state["settings"], "cacheStats": {"totalHuman": "12 MB"}})
        elif path == "/api/studio/gpu":
            self._send_json(200, {"activeLeases": state["leases"]})
        elif path == "/api/studio/channels":
            self._send_json(200, {"available": True, "channels": [{"id": "swas", "online": True}]})
        elif path == "/api/studio/recipes":
            self._send_json(200, {"recipes": state["recipes"]})
        elif path == "/api/studio/catalog":
            self._send_json(200, {
                "summary": {"available": True, "totalModels": 2},
                "assetsByFamily": {
                    "krea2": {
                        "diffusion_models": [
                            {"canonical_filename": "krea2_turbo_int8_convrot.safetensors", "role": "diffusion_model", "size_human": "6.0 GB", "preferred_source": "tier1_url"}
                        ],
                        "loras": [
                            {"canonical_filename": "krea2_cc_mj_softglow.safetensors", "role": "lora", "size_human": "150 MB", "preferred_source": "tier2_gdrive", "trigger_words": ["soft glow"], "notes": "柔光"}
                        ],
                    }
                },
            })
        elif path.startswith("/api/studio/jobs/"):
            jid = path.rsplit("/", 1)[-1]
            state["job_polls"] += 1
            job = dict(state["jobs"].get(jid) or {"id": jid, "status": "done"})
            if state["job_polls"] >= 2:
                job["status"] = "done"
            outs = state["outputs_by_job"].get(jid, []) if job.get("status") == "done" else []
            self._send_json(200, {"job": job, "outputs": outs})
        elif path == "/api/studio/jobs":
            self._send_json(200, {"jobs": list(state["jobs"].values())})
        elif path == "/api/studio/outputs":
            self._send_json(200, {"outputs": [{"id": "out_1", "jobId": "sjob_1", "localPath": "/tmp/o1.png"}], "total": 1})
        elif path.startswith("/api/studio/copilot/reverse-prompt/"):
            self._send_json(200, {
                "task": {
                    "id": "rev_1",
                    "status": "done",
                    "result": {"prompt": "masterpiece portrait", "channelId": "colab_gpu", "channelLabel": "Colab", "model": "qwen3vl", "style": "zh_natural"},
                }
            })
        else:
            self._send_json(404, {"error": f"not found: {path}"})

    def do_POST(self) -> None:
        state = self.server.state  # type: ignore[attr-defined]
        state["headers_seen"].append((self.command, self.path, self.headers.get("X-Grock-Caller", "")))
        length = int(self.headers.get("Content-Length") or "0")
        raw = self.rfile.read(length)
        if self.path == "/api/studio/uploads":
            state["upload_count"] += 1
            up_path = os.path.join(state["uploads_dir"], f"ref_{state['upload_count']}.png")
            with open(up_path, "wb") as f:
                f.write(b"pngdata")
            self._send_json(201, {"path": up_path, "filename": "local.png", "size": len(raw)})
            return

        body = json.loads(raw.decode("utf-8")) if raw else {}
        if self.path == "/api/studio/jobs":
            state["submitted_jobs"].append(body)
            gpu = str(body.get("gpuType") or "L4").upper()
            if gpu == "A100" and not body.get("confirmPaidGpu"):
                self._send_json(409, {
                    "error": "选择 A100 高算力卡消耗 CU 较高，需先向用户确认",
                    "requiresConfirm": True,
                    "confirmFlag": "confirmPaidGpu",
                    "rule": "aiAllowPaidGpu",
                    "gpuType": "A100",
                })
                return
            jid = f"sjob_{len(state['submitted_jobs'])}"
            job = {"id": jid, "recipeId": body.get("recipeId"), "status": "queued", "params": body.get("params")}
            state["jobs"][jid] = job
            state["outputs_by_job"][jid] = [{"id": f"out_{jid}", "jobId": jid, "localPath": f"/tmp/{jid}.png"}]
            self._send_json(202, {"job": job})
            return

        if self.path == "/api/studio/copilot/reverse-prompt":
            self._send_json(202, {"task": {"id": "rev_1", "status": "running"}})
            return
        if self.path == "/api/studio/copilot/enhance-prompt":
            self._send_json(200, {"prompt": body.get("prompt", "") + ", golden light", "channelId": "swas", "channelLabel": "SWAS", "model": "qwen"})
            return
        if self.path == "/api/studio/workflows/inspect":
            self._send_json(200, {
                "format": "api_json",
                "nodeCount": 5,
                "draftRecipe": {"id": "wf_custom_1", "name": body.get("name") or "Imported", "engine": "colab_comfy", "mediaType": "image"},
            })
            return
        if self.path == "/api/studio/recipes":
            self._send_json(201, {"recipe": body})
            return
        self._send_json(404, {"error": f"not found: {self.path}"})


class GrockStudioTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.uploads_dir = os.path.join(self.tmp.name, "studio", "uploads")
        os.makedirs(self.uploads_dir, exist_ok=True)
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), MockStudioHandler)
        self.server.state = {  # type: ignore[attr-defined]
            "settings": {"aiApiEnabled": True, "aiAllowPaidGpu": "ask", "aiMaxBatchPerJob": 2},
            "leases": [{"sessionName": "studio-l4-1001", "gpuType": "L4", "status": "ready", "loadedFamily": "krea2"}],
            "recipes": [
                {
                    "id": "colab_krea2_t2i",
                    "name": "Krea2",
                    "engine": "colab_comfy",
                    "category": "generate",
                    "family": "krea2",
                    "minVramGb": 24,
                    "presets": [{"id": "soft", "label": "柔光", "values": {"steps": 10, "cfg": 1.2}}],
                    "inputs": [
                        {"key": "prompt", "type": "textarea", "label": "描述", "required": True},
                        {"key": "images", "type": "image_list", "label": "底图", "default": []},
                        {"key": "loras", "type": "lora_stack", "label": "LoRA", "default": []},
                        {"key": "ratio", "type": "ratio_chips", "label": "比例", "default": "3:4"},
                        {"key": "batch", "type": "stepper", "label": "张数", "default": 2},
                    ],
                }
            ],
            "uploads_dir": self.uploads_dir,
            "upload_count": 0,
            "submitted_jobs": [],
            "jobs": {},
            "outputs_by_job": {},
            "job_polls": 0,
            "headers_seen": [],
        }
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.base_url = f"http://127.0.0.1:{self.server.server_port}"
        self.old_url = os.environ.get("GROCK_URL")
        self.old_tok = os.environ.get("GROCK_TOKEN")
        self.old_data = os.environ.get("GROCK_STUDIO_DATA_DIR")
        os.environ["GROCK_URL"] = self.base_url
        os.environ["GROCK_TOKEN"] = "test-tok"
        os.environ["GROCK_STUDIO_DATA_DIR"] = self.tmp.name

    def tearDown(self) -> None:
        self.server.shutdown()
        self.server.server_close()
        for k, prev in (("GROCK_URL", self.old_url), ("GROCK_TOKEN", self.old_tok), ("GROCK_STUDIO_DATA_DIR", self.old_data)):
            if prev is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = prev
        self.tmp.cleanup()

    def test_cli_status_submit_auto_upload_guardrails_and_wait(self) -> None:
        st = gs.get_status()
        self.assertEqual(st["settings"]["aiAllowPaidGpu"], "ask")
        self.assertEqual(len(st["gpu"]["activeLeases"]), 1)

        assets = gs.list_assets(family="krea2", role="lora", search="soft glow")
        self.assertEqual(len(assets["assets"]), 1)
        self.assertEqual(assets["assets"][0]["triggerWords"], ["soft glow"])

        # Create one external image (must auto-upload) and one already inside /studio/uploads/ (must skip upload)
        ext_img = os.path.join(self.tmp.name, "external.png")
        with open(ext_img, "wb") as f:
            f.write(b"extpng")
        managed_img = os.path.join(self.uploads_dir, "already.png")
        with open(managed_img, "wb") as f:
            f.write(b"alreadypng")

        res = gs.submit_job(
            recipe_id="colab_krea2_t2i",
            prompt="sunlit hanfu portrait",
            preset_id="soft",
            images=[ext_img, managed_img],
            loras=["krea2_cc_mj_softglow.safetensors:0.8:0.4"],
            width=1000,
            height=1400,
            batch=1,
            wait=True,
            poll_sec=0.2,
        )
        self.assertEqual(res["job"]["status"], "done")
        self.assertEqual(len(res["outputs"]), 1)
        sub = self.server.state["submitted_jobs"][-1]  # type: ignore[attr-defined]
        self.assertEqual(sub["caller"], "ai")
        self.assertEqual(sub["params"]["steps"], 10)
        self.assertEqual(sub["params"]["ratio"], "custom")
        self.assertEqual(sub["params"]["custom_width"], 992)
        self.assertEqual(sub["params"]["custom_height"], 1408)
        self.assertEqual(sub["params"]["loras"], [{"name": "krea2_cc_mj_softglow.safetensors", "strength": 0.8, "strength_clip": 0.4}])
        self.assertEqual(self.server.state["upload_count"], 1)  # type: ignore[attr-defined]
        self.assertEqual(sub["params"]["images"][1], managed_img)

        # Paid GPU guardrail triggers StudioAPIError(409, confirmFlag="confirmPaidGpu")
        with self.assertRaises(gs.StudioAPIError) as ctx:
            gs.submit_job(recipe_id="colab_krea2_t2i", prompt="a", gpu_type="A100")
        err_dict = ctx.exception.to_dict()
        self.assertEqual(err_dict["status"], 409)
        self.assertTrue(err_dict["requiresConfirm"])
        self.assertEqual(err_dict["confirmFlag"], "confirmPaidGpu")

        # Retrying with confirm_paid_gpu=True succeeds
        ok_a100 = gs.submit_job(recipe_id="colab_krea2_t2i", prompt="a", gpu_type="A100", confirm_paid_gpu=True)
        self.assertEqual(ok_a100["job"]["status"], "queued")

        # Async reverse + enhance + workflow import save
        rev = gs.reverse_prompt(managed_img, channel_id="colab_gpu")
        self.assertEqual(rev["prompt"], "masterpiece portrait")
        enh = gs.enhance_prompt("girl")
        self.assertIn("golden light", enh["prompt"])
        wf = gs.import_workflow(workflow_json='{"1":{"class_type":"KSampler"}}', name="MyFlow", save=True)
        self.assertEqual(wf["savedRecipe"]["name"], "MyFlow")
        # Confirm X-Grock-Caller: ai sent on requests
        self.assertTrue(all(h == "ai" for _, _, h in self.server.state["headers_seen"]))  # type: ignore[attr-defined]

    def test_mcp_stdio_newline_and_content_length_roundtrip(self) -> None:
        env = dict(os.environ)
        env["GROCK_URL"] = self.base_url
        env["GROCK_TOKEN"] = "test-tok"
        proc = subprocess.Popen(
            [sys.executable, os.path.join(SCRIPTS_DIR, "grock_studio_mcp.py")],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
        )
        assert proc.stdin and proc.stdout

        reqs = [
            {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05"}},
            {"jsonrpc": "2.0", "method": "notifications/initialized"},
            {"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": {}},
            {"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": {"name": "studio_status", "arguments": {}}},
            {"jsonrpc": "2.0", "id": 4, "method": "tools/call", "params": {"name": "studio_submit_job", "arguments": {"recipeId": "colab_krea2_t2i", "prompt": "hi", "gpuType": "A100"}}},
            {"jsonrpc": "2.0", "id": 5, "method": "tools/call", "params": {"name": "studio_submit_job", "arguments": {"recipeId": "colab_krea2_t2i", "prompt": "hi", "batch": 1}}},
        ]
        input_bytes = "".join(json.dumps(r) + "\n" for r in reqs).encode("utf-8")
        out_raw, err_raw = proc.communicate(input=input_bytes, timeout=15)
        self.assertEqual(proc.returncode, 0, f"stderr: {err_raw.decode('utf-8', 'replace')}")
        lines = [json.loads(line) for line in out_raw.decode("utf-8").splitlines() if line.strip()]
        self.assertEqual([x["id"] for x in lines], [1, 2, 3, 4, 5])
        self.assertEqual(lines[0]["result"]["serverInfo"]["name"], "grock-studio")
        tool_names = [t["name"] for t in lines[1]["result"]["tools"]]
        self.assertIn("studio_submit_job", tool_names)
        self.assertIn("studio_view_image", tool_names)
        self.assertEqual(len(tool_names), 12)
        # Status call ok
        self.assertFalse(lines[2]["result"]["isError"])
        # A100 without confirm -> isError=True with structured confirmFlag
        self.assertTrue(lines[3]["result"]["isError"])
        err_payload = json.loads(lines[3]["result"]["content"][0]["text"])
        self.assertEqual(err_payload["confirmFlag"], "confirmPaidGpu")
        # Regular L4 submit ok
        self.assertFalse(lines[4]["result"]["isError"])
        ok_payload = json.loads(lines[4]["result"]["content"][0]["text"])
        self.assertEqual(ok_payload["job"]["recipeId"], "colab_krea2_t2i")

        # Content-Length framing round-trip check
        proc2 = subprocess.Popen(
            [sys.executable, os.path.join(SCRIPTS_DIR, "grock_studio_mcp.py")],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
        )
        msg_bytes = json.dumps({"jsonrpc": "2.0", "id": 9, "method": "ping", "params": {}}).encode("utf-8")
        framed_in = f"Content-Length: {len(msg_bytes)}\r\n\r\n".encode("ascii") + msg_bytes
        out2, err2 = proc2.communicate(input=framed_in, timeout=10)
        self.assertEqual(proc2.returncode, 0, f"stderr2: {err2.decode('utf-8', 'replace')}")
        self.assertIn(b"Content-Length:", out2)
        hdr, body_raw = out2.split(b"\r\n\r\n", 1)
        self.assertEqual(json.loads(body_raw.decode("utf-8"))["id"], 9)

    def test_view_image_resize_alpha_and_mcp_image_blocks(self) -> None:
        from PIL import Image

        # 1. Large opaque PNG -> resized RGB JPEG
        opaque_path = os.path.join(self.uploads_dir, "big_opaque.png")
        Image.new("RGB", (2400, 1600), (200, 100, 50)).save(opaque_path, format="PNG")
        res_jpeg = gs.view_image(local_path=opaque_path, max_size=512)
        self.assertEqual(res_jpeg["origWidth"], 2400)
        self.assertEqual(res_jpeg["sentWidth"], 512)
        self.assertEqual(res_jpeg["sentHeight"], 341)
        self.assertEqual(res_jpeg["mimeType"], "image/jpeg")
        self.assertTrue(len(res_jpeg["dataBase64"]) > 0)

        # 2. Transparent RGBA PNG -> preserved as PNG
        alpha_path = os.path.join(self.uploads_dir, "cutout.png")
        im_rgba = Image.new("RGBA", (1500, 1500), (255, 0, 0, 255))
        im_rgba.putpixel((0, 0), (0, 0, 0, 0))
        im_rgba.save(alpha_path, format="PNG")
        res_png = gs.view_image(local_path=alpha_path, max_size=600)
        self.assertEqual(res_png["mimeType"], "image/png")
        self.assertEqual(res_png["sentWidth"], 600)
        self.assertEqual(res_png["sentHeight"], 600)

        # 3. job_id resolves contact sheet by default and single image when prefer_contact_sheet=False
        sheet_path = os.path.join(self.uploads_dir, "sheet.jpg")
        img0_path = os.path.join(self.uploads_dir, "single.png")
        Image.new("RGB", (400, 400), (10, 20, 30)).save(sheet_path, format="JPEG")
        Image.new("RGB", (400, 400), (80, 90, 100)).save(img0_path, format="PNG")
        self.server.state["jobs"]["sjob_sheet"] = {"id": "sjob_sheet", "status": "done"}  # type: ignore[attr-defined]
        self.server.state["outputs_by_job"]["sjob_sheet"] = [  # type: ignore[attr-defined]
            {"id": "out_single", "jobId": "sjob_sheet", "kind": "image", "localPath": img0_path},
            {"id": "out_sheet", "jobId": "sjob_sheet", "kind": "contact_sheet", "localPath": sheet_path},
        ]
        self.server.state["job_polls"] = 5  # type: ignore[attr-defined]
        res_cs = gs.view_image(job_id="sjob_sheet", prefer_contact_sheet=True)
        self.assertEqual(res_cs["localPath"], sheet_path)
        res_single = gs.view_image(job_id="sjob_sheet", prefer_contact_sheet=False)
        self.assertEqual(res_single["localPath"], img0_path)

        # 4. MCP stdio call returns both text metadata block and base64 image block
        env = dict(os.environ)
        env["GROCK_URL"] = self.base_url
        env["GROCK_TOKEN"] = "test-tok"
        proc = subprocess.Popen(
            [sys.executable, os.path.join(SCRIPTS_DIR, "grock_studio_mcp.py")],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
        )
        reqs = [
            {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05"}},
            {"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "studio_view_image", "arguments": {"jobId": "sjob_sheet", "maxSize": 512}}},
        ]
        out_raw, err_raw = proc.communicate(input=("".join(json.dumps(r) + "\n" for r in reqs)).encode("utf-8"), timeout=15)
        self.assertEqual(proc.returncode, 0, f"stderr: {err_raw.decode('utf-8', 'replace')}")
        resps = [json.loads(x) for x in out_raw.decode("utf-8").splitlines() if x.strip()]
        call_res = resps[1]["result"]
        self.assertFalse(call_res["isError"])
        self.assertEqual(len(call_res["content"]), 2)
        self.assertEqual(call_res["content"][0]["type"], "text")
        meta = json.loads(call_res["content"][0]["text"])
        self.assertNotIn("dataBase64", meta)
        self.assertEqual(meta["output"]["kind"], "contact_sheet")
        self.assertEqual(call_res["content"][1]["type"], "image")
        self.assertEqual(call_res["content"][1]["mimeType"], "image/jpeg")
        self.assertTrue(len(call_res["content"][1]["data"]) > 10)

    def test_view_video_storyboard_and_mcp_image_block(self) -> None:
        import base64
        import io
        import shutil
        from PIL import Image

        if not shutil.which("ffmpeg"):
            self.skipTest("ffmpeg not installed")

        vid_path = os.path.join(self.uploads_dir, "sample_clip.mp4")
        proc = subprocess.run(
            [
                "ffmpeg", "-y", "-v", "error",
                "-f", "lavfi", "-i", "testsrc=duration=2:size=320x240:rate=15",
                "-pix_fmt", "yuv420p", vid_path,
            ],
            capture_output=True,
            text=True,
            timeout=20,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)

        res_sb = gs.view_image(local_path=vid_path, max_size=512)
        self.assertEqual(res_sb["mediaType"], "video")
        self.assertTrue(res_sb["storyboard"])
        self.assertEqual(res_sb["mimeType"], "image/jpeg")
        self.assertEqual(res_sb["origWidth"], 320)
        self.assertEqual(res_sb["origHeight"], 240)
        self.assertGreater(res_sb["durationSec"], 1.5)
        self.assertAlmostEqual(res_sb["fps"], 15.0, places=1)
        raw_sb = base64.b64decode(res_sb["dataBase64"])
        with Image.open(io.BytesIO(raw_sb)) as sb_im:
            self.assertGreaterEqual(sb_im.width, 320)
            self.assertLessEqual(sb_im.width, 512)
            self.assertLessEqual(sb_im.height, 512)

        self.server.state["jobs"]["sjob_vid"] = {"id": "sjob_vid", "status": "done"}  # type: ignore[attr-defined]
        self.server.state["outputs_by_job"]["sjob_vid"] = [  # type: ignore[attr-defined]
            {"id": "out_vid_1", "jobId": "sjob_vid", "kind": "video", "localPath": vid_path},
        ]
        env = dict(os.environ)
        env["GROCK_URL"] = self.base_url
        env["GROCK_TOKEN"] = "test-tok"
        mcp_proc = subprocess.Popen(
            [sys.executable, os.path.join(SCRIPTS_DIR, "grock_studio_mcp.py")],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
        )
        reqs = [
            {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": "2024-11-05"}},
            {"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": {"name": "studio_view_image", "arguments": {"jobId": "sjob_vid", "maxSize": 512}}},
        ]
        out_raw, err_raw = mcp_proc.communicate(input=("".join(json.dumps(r) + "\n" for r in reqs)).encode("utf-8"), timeout=20)
        self.assertEqual(mcp_proc.returncode, 0, f"stderr: {err_raw.decode('utf-8', 'replace')}")
        resps = [json.loads(x) for x in out_raw.decode("utf-8").splitlines() if x.strip()]
        call_res = resps[1]["result"]
        self.assertFalse(call_res["isError"])
        self.assertEqual(len(call_res["content"]), 2)
        meta = json.loads(call_res["content"][0]["text"])
        self.assertTrue(meta["storyboard"])
        self.assertEqual(meta["mediaType"], "video")
        self.assertEqual(call_res["content"][1]["type"], "image")
        self.assertEqual(call_res["content"][1]["mimeType"], "image/jpeg")

    def test_audio_upload_local_ffmpeg_and_view_audio(self) -> None:
        import shutil
        if not shutil.which("ffmpeg"):
            self.skipTest("ffmpeg not installed")

        aud_path = os.path.join(self.tmp.name, "voice.wav")
        proc = subprocess.run(
            [
                "ffmpeg", "-y", "-v", "error",
                "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=32000:duration=1.5",
                aud_path,
            ],
            capture_output=True, text=True, timeout=20,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)

        # Register audio + local_ffmpeg + H3 video recipes on mock server
        self.server.state["recipes"].extend([  # type: ignore[attr-defined]
            {
                "id": "colab_minimax_music3",
                "name": "Music 3",
                "engine": "colab_comfy",
                "category": "audio",
                "mediaType": "audio",
                "family": "minimax_music3",
                "inputs": [{"key": "prompt", "type": "textarea"}],
            },
            {
                "id": "local_video_tool",
                "name": "本地剪辑",
                "engine": "local_ffmpeg",
                "category": "tools",
                "mediaType": "video",
                "family": "local_tools",
                "inputs": [{"key": "op", "default": "merge"}, {"key": "videos", "type": "video_list"}],
            },
        ])
        self.assertEqual([r["id"] for r in gs.list_recipes(category="audio")], ["colab_minimax_music3"])

        # Upload audio & auto-upload extend_video / reference_audio / videos
        aud_up = gs.upload_image(aud_path)
        self.assertIn("path", aud_up)

        vid1 = os.path.join(self.uploads_dir, "v1.mp4")
        vid2 = os.path.join(self.uploads_dir, "v2.mp4")
        for vp in (vid1, vid2):
            with open(vp, "wb") as f:
                f.write(b"\x00\x00\x00\x18ftypmp42")

        res_merge = gs.submit_job(
            recipe_id="local_video_tool",
            videos=[vid1, vid2],
            gpu_type="A100",
        )
        self.assertEqual(res_merge["job"]["recipeId"], "local_video_tool")
        submitted = self.server.state["submitted_jobs"][-1]  # type: ignore[attr-defined]
        self.assertNotIn("gpuType", submitted)
        self.assertEqual(len(submitted["params"]["videos"]), 2)

        res_h3 = gs.submit_job(
            recipe_id="colab_krea2_t2i",
            prompt="clone voice",
            extend_video=vid1,
            reference_audio=aud_path,
        )
        self.assertEqual(res_h3["job"]["recipeId"], "colab_krea2_t2i")
        sub_h3 = self.server.state["submitted_jobs"][-1]  # type: ignore[attr-defined]
        self.assertTrue(sub_h3["params"]["reference_audio"].endswith(".png") or os.path.exists(sub_h3["params"]["reference_audio"]))
        self.assertEqual(sub_h3["params"]["extend_video"], os.path.abspath(vid1))

        # view_image returns audio metadata without dataBase64
        v_aud = gs.view_image(local_path=aud_path)
        self.assertEqual(v_aud["mediaType"], "audio")
        self.assertFalse(v_aud["storyboard"])
        self.assertNotIn("dataBase64", v_aud)
        self.assertGreater(v_aud["durationSec"], 1.0)
        self.assertEqual(v_aud["sampleRate"], 32000)


if __name__ == "__main__":
    unittest.main()
