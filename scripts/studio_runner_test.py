import copy
import json
import os
import struct
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import studio_runner as sr


class StudioRunnerTests(unittest.TestCase):
    def test_proxy_and_bailian_env_hygiene(self):
        base = {
            "ALL_PROXY": "http://127.0.0.1:7890",
            "all_proxy": "http://127.0.0.1:7890",
            "HTTP_PROXY": "http://127.0.0.1:7890",
            "HTTPS_PROXY": "http://127.0.0.1:7890",
            "DASHSCOPE_API_KEY": "sk-ambient",
            "DASHSCOPE_BASE_URL": "https://ambient.example",
            "PATH": "/usr/bin",
        }
        stripped = sr.strip_proxy_env(base)
        self.assertNotIn("ALL_PROXY", stripped)
        self.assertNotIn("all_proxy", stripped)
        self.assertEqual(stripped["HTTP_PROXY"], "http://127.0.0.1:7890")
        self.assertEqual(stripped["PATH"], "/usr/bin")

        swas_env = sr.build_bailian_env("swas", "http://127.0.0.1:18790", base)
        self.assertEqual(swas_env["BAILIAN_CALLER_TYPE"], "script")
        self.assertEqual(swas_env["BAILIAN_CALLER_NAME"], "grock-gateway")
        self.assertEqual(swas_env["NO_COLOR"], "1")
        self.assertNotIn("DASHSCOPE_API_KEY", swas_env)
        self.assertNotIn("DASHSCOPE_BASE_URL", swas_env)
        self.assertNotIn("ALL_PROXY", swas_env)
        self.assertNotIn("HTTP_PROXY", swas_env)
        self.assertIn("127.0.0.1", swas_env["NO_PROXY"])

        tp_env = sr.build_bailian_env("token-plan", "https://token-plan.maas.qianwenaiapi.com", base)
        self.assertNotIn("DASHSCOPE_API_KEY", tp_env)
        self.assertEqual(tp_env["ALL_PROXY"], "http://127.0.0.1:7890")

    def test_bailian_cmd_and_warnings(self):
        recipe_t2i = {
            "id": "bl_t2i",
            "name": "百炼 · 文生图",
            "inputs": [
                {"key": "prompt", "type": "textarea", "default": ""},
                {"key": "model", "type": "channel_model_select", "default": "auto_default"},
                {"key": "size", "type": "ratio_chips", "default": "3:4"},
                {"key": "n", "type": "stepper", "default": 2},
                {"key": "watermark", "type": "toggle", "default": False},
                {"key": "seed", "type": "seed", "default": -1},
            ],
            "bailian": {
                "command": ["image", "generate"],
                "arg_map": {
                    "prompt": "--prompt",
                    "model": "--model",
                    "size": "--size",
                    "n": "--n",
                    "watermark": "--watermark",
                    "seed": "--seed",
                },
            },
        }
        cmd, meta = sr.build_bailian_cmd(
            {
                "recipe": recipe_t2i,
                "params": {"prompt": "一朵荷花", "model": "auto_default", "seed": -1, "n": 2},
                "channel": {"id": "swas", "label": "SWAS 代理", "defaultImageModel": "qwen-image-3.0-pro"},
                "out_dir": "/tmp/out",
                "prefix": "p1",
            }
        )
        self.assertEqual(cmd[:4], ["bl", "--config", "swas", "image"])
        self.assertIn("generate", cmd)
        self.assertNotIn("--model", cmd)
        self.assertNotIn("--seed", cmd)
        self.assertIn("--watermark", cmd)
        wm_idx = cmd.index("--watermark")
        self.assertEqual(cmd[wm_idx + 1], "false")
        self.assertEqual(meta["model"], "qwen-image-3.0-pro")

        recipe_edit = {
            "id": "bl_img_edit",
            "name": "百炼 · 改图",
            "inputs": [{"key": "watermark", "default": False}],
            "bailian": {
                "command": ["image", "edit"],
                "arg_map": {"images": "--image", "prompt": "--prompt", "model": "--model", "seed": "--seed"},
            },
        }
        cmd_e, _ = sr.build_bailian_cmd(
            {
                "recipe": recipe_edit,
                "params": {"images": ["/tmp/a.png", "/tmp/b.png"], "prompt": "合体", "model": "wan2.7-image", "seed": 42},
                "channel": {"id": "default", "label": "API 直连"},
                "out_dir": "/tmp/out",
            }
        )
        self.assertEqual(cmd_e.count("--image"), 2)
        self.assertIn("wan2.7-image", cmd_e)
        self.assertIn("42", cmd_e)

        warns = sr.parse_bailian_stderr_warnings('{"level":"warning","message":"Fallback to default profile"}\ninfo line\nWarning: test\n')
        self.assertEqual(len(warns), 2)

    def test_safetensors_validator(self):
        with tempfile.TemporaryDirectory() as td:
            bad_small = os.path.join(td, "small.safetensors")
            with open(bad_small, "wb") as f:
                f.write(b"123")
            ok, _ = sr.is_valid_safetensors(bad_small, min_bytes=64)
            self.assertFalse(ok)

            bad_hdr = os.path.join(td, "badhdr.safetensors")
            with open(bad_hdr, "wb") as f:
                f.write(struct.pack("<Q", 99999999))
                f.write(b"{}" + b"\x00" * 128)
            ok, _ = sr.is_valid_safetensors(bad_hdr, min_bytes=64)
            self.assertFalse(ok)

            good = os.path.join(td, "good.safetensors")
            hdr_bytes = b'{"weight":{"dtype":"I8","shape":[1,1],"data_offsets":[0,1]}}'
            with open(good, "wb") as f:
                f.write(struct.pack("<Q", len(hdr_bytes)))
                f.write(hdr_bytes)
                f.write(b"\x00" * 128)
            ok, _ = sr.is_valid_safetensors(good, min_bytes=64)
            self.assertTrue(ok)

    def test_catalog_cross_family_asset_resolution(self):
        idx_path = "/root/comfy-asset-hub/catalog/index.json"
        if not os.path.exists(idx_path):
            self.skipTest("catalog/index.json not present")
        idx = sr.load_catalog_index("/root/comfy-asset-hub")
        for fn, expected_tier in [
            ("qwen_image_vae.safetensors", "tier1_url"),
            ("flux2-vae_small.safetensors", "tier1_url"),
            ("Krea2-Moody-Mix-premium_int8_convrot.safetensors", "tier2_gdrive"),
            ("Qwen2.1 一致性无偏移_GH_V1.0.safetensors", "tier2_gdrive"),
            ("FLUX.1-Turbo-Alpha.safetensors", "tier3_quark"),
        ]:
            res = sr.resolve_asset_source(idx, fn)
            self.assertIsNotNone(res, f"missing {fn}")
            self.assertEqual(res["preferred_source"], expected_tier, fn)

    def test_comfy_graph_compiler_macros_and_types(self):
        # 1. Krea2 dual_pass=False vs True + lora_chain
        krea2_recipe = {
            "id": "colab_krea2_t2i",
            "defaults": {
                "diffusion_model": "krea2_turbo_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_4b_fp8_scaled.safetensors",
                "vae": "qwen_image_vae.safetensors",
            },
            "inputs": [
                {"key": "ratio", "default": "3:4", "options": [{"value": "3:4", "width": 896, "height": 1152}]},
                {"key": "steps", "default": 8},
                {"key": "sampler_name", "default": "euler"},
                {"key": "dual_pass", "default": False},
            ],
            "comfy": {
                "graph": {
                    "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
                    "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "{{text_encoder}}", "type": "krea2"}},
                    "3": {"class_type": "VAELoader", "inputs": {"vae_name": "{{vae}}"}},
                    "6": {"class_type": "EmptyLatentImage", "inputs": {"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
                    "7": {"class_type": "KSamplerAdvanced", "inputs": {"model": ["1", 0], "noise_seed": "{{seed}}", "steps": "{{steps}}", "end_at_step": "{{steps}}", "return_with_leftover_noise": "disable"}},
                    "8": {"class_type": "VAEDecode", "inputs": {"samples": ["7", 0], "vae": ["3", 0]}},
                    "9": {"class_type": "SaveImage", "inputs": {"images": ["8", 0], "filename_prefix": "{{prefix}}"}},
                    "10": {"class_type": "LatentUpscaleBy", "inputs": {"samples": ["7", 0], "scale_by": 1.5}},
                    "11": {"class_type": "KSamplerAdvanced", "inputs": {"model": ["1", 0], "noise_seed": "{{seed_plus_1}}", "steps": 10}},
                    "12": {"class_type": "VAEDecode", "inputs": {"samples": ["11", 0], "vae": ["3", 0]}},
                    "13": {"class_type": "SaveImage", "inputs": {"images": ["12", 0], "filename_prefix": "{{prefix}}_2x"}},
                },
                "macros": {
                    "conditional": [
                        {
                            "param": "dual_pass",
                            "if_true": {"patch_nodes": {"7": {"inputs": {"return_with_leftover_noise": "enable"}}}, "remove_nodes": ["8", "9"]},
                            "if_false": {"patch_nodes": {"7": {"inputs": {"return_with_leftover_noise": "disable"}}}, "remove_nodes": ["10", "11", "12", "13"]},
                        }
                    ],
                    "lora_chain": {"param": "loras", "base_ref": ["1", 0], "node_id_start": 100},
                },
            },
        }
        g1 = sr.compile_comfy_graph(
            krea2_recipe,
            {"loras": [{"name": "krea2_cc_fengqing_portrait.safetensors", "strength": 0.65}], "dual_pass": False},
            seed=123,
            prefix="test1",
        )
        self.assertNotIn("11", g1)
        self.assertIn("9", g1)
        self.assertIn("100", g1)
        self.assertEqual(g1["7"]["inputs"]["model"], ["100", 0])
        self.assertIs(type(g1["6"]["inputs"]["width"]), int)
        self.assertEqual(g1["6"]["inputs"]["width"], 896)
        self.assertEqual(g1["7"]["inputs"]["noise_seed"], 123)

        g2 = sr.compile_comfy_graph(
            krea2_recipe,
            {"loras": [{"name": "a.safetensors", "strength": 0.5}, {"name": "b.safetensors", "strength": 0.7}], "dual_pass": True},
            seed=99,
            prefix="test2",
        )
        self.assertNotIn("9", g2)
        self.assertIn("13", g2)
        self.assertEqual(g2["7"]["inputs"]["return_with_leftover_noise"], "enable")
        self.assertEqual(g2["7"]["inputs"]["model"], ["101", 0])
        self.assertEqual(g2["11"]["inputs"]["model"], ["101", 0])
        self.assertEqual(g2["11"]["inputs"]["noise_seed"], 100)

        # 2. Qwen2.1 image_list macro
        qw_edit = {
            "id": "colab_qwen21_edit",
            "defaults": {"diffusion_model": "qwen_image_2.1_turbo_int8_convrot.safetensors", "text_encoder": "qwen3vl_8b_int8_convrot.safetensors", "vae": "qwen_image_2.1_vae_bf16.safetensors"},
            "inputs": [{"key": "ratio", "default": "3:4", "options": [{"value": "3:4", "width": 896, "height": 1152}]}],
            "comfy": {
                "graph": {
                    "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{diffusion_model}}"}},
                    "5": {"class_type": "TextEncodeQwenImage21", "inputs": {"prompt": "{{prompt}}", "resolution": 0}},
                },
                "macros": {
                    "image_list": {"param": "images", "target_node": "5", "input_prefix": "images.image_", "start_index": 1, "megapixels": 1.0, "resolution_steps": 32, "node_id_start": 200},
                },
            },
        }
        ge = sr.compile_comfy_graph(qw_edit, {"prompt": "keep face"}, seed=7, prefix="e1", remote_images=["ref1.png", "ref2.png"])
        self.assertEqual(ge["200"]["inputs"]["image"], "ref1.png")
        self.assertEqual(ge["202"]["inputs"]["image"], "ref2.png")
        self.assertEqual(ge["5"]["inputs"]["images.image_1"], ["201", 0])
        self.assertEqual(ge["5"]["inputs"]["images.image_2"], ["203", 0])

        req = sr.extract_required_assets(g2)
        fns = {x["filename"]: x["subdir"] for x in req}
        self.assertEqual(fns["a.safetensors"], "loras")
        self.assertEqual(fns["qwen_image_vae.safetensors"], "vae")

    def test_colab_parsers_and_external_session_guard(self):
        sample_sessions = (
            "[colab] Pruned 0 stale local session(s).\n"
            "[my-research] m-s-abc123 | Hardware: A100 | Shape: Standard | Variant: GPU\n"
            "[studio-l4-9911] m-s-xyz789 | Hardware: L4 | Shape: Standard | Variant: GPU\n"
        )
        parsed = sr.parse_colab_sessions(sample_sessions)
        self.assertEqual(len(parsed), 2)
        self.assertFalse(parsed[0]["studioManaged"])
        self.assertTrue(parsed[1]["studioManaged"])
        self.assertEqual(parsed[1]["hardware"], "L4")

        usage = sr.parse_colab_usage("Current balance: 558.12 compute units\nUsage rate: 1.97/hr\nActive assignments: 1\n")
        self.assertAlmostEqual(usage["balance"], 558.12)
        self.assertAlmostEqual(usage["ratePerHour"], 1.97)
        self.assertEqual(usage["activeAssignments"], 1)

        with self.assertRaises(ValueError):
            sr.cmd_gpu_stop("my-research")
        with self.assertRaises(ValueError):
            sr.cmd_gpu_free("my-research")

    def test_generated_remote_scripts_compile(self):
        boot_src = sr._generate_remote_bootstrap_script(
            custom_nodes=["https://github.com/nova452/ComfyUI-ConditioningKrea2Rebalance.git"],
            tier1_assets=[{"filename": "krea2_turbo_int8_convrot.safetensors", "subdir": "diffusion_models", "url": "https://example.com/a.safetensors", "requires_hf_token": False}],
            tier3_assets=[{"filename": "test_lora.safetensors", "subdir": "loras", "tmp_path": "/tmp/grock_tier3/test_lora.safetensors"}],
            has_gdrive_manifest=True,
            has_hf_token=True,
            unload_before=True,
        )
        compile(boot_src, "remote_bootstrap.py", "exec")
        self.assertIn("/tmp/grock_tier3/test_lora.safetensors", boot_src)
        self.assertIn("place_and_verify_tier3()", boot_src)

        prompt_src = sr._generate_remote_prompt_script({"1": {"class_type": "UNETLoader", "inputs": {}}}, total_steps=8)
        compile(prompt_src, "remote_prompt.py", "exec")

    def test_ensure_studio_session_enforces_gpu_match(self):
        class FakeProc:
            def __init__(self, stdout="", stderr="", returncode=0):
                self.stdout = stdout
                self.stderr = stderr
                self.returncode = returncode

        state = {"created": False, "stopped": [], "new_cmds": []}

        def fake_run_colab(cmd, log_fp=None, check=False, timeout=25):
            if cmd[0] == "sessions":
                return FakeProc(stdout="LIST")
            if cmd[0] == "stop":
                state["stopped"].append(cmd)
                return FakeProc()
            if cmd[0] == "new":
                state["created"] = True
                state["new_cmds"].append(cmd)
                return FakeProc(stdout="studio-h100-9999 m-2 H100\n")
            return FakeProc()

        def fake_parse_sessions(raw):
            if state["created"]:
                return [{
                    "name": "studio-h100-9999",
                    "endpoint": "m-2",
                    "hardware": "H100",
                    "shape": "Standard",
                    "variant": "GPU",
                    "studioManaged": True,
                }]
            return [{
                "name": "studio-l4-1001",
                "endpoint": "m-1",
                "hardware": "L4",
                "shape": "Standard",
                "variant": "GPU",
                "studioManaged": True,
            }]

        with mock.patch.object(sr, "_run_colab", side_effect=fake_run_colab), mock.patch.object(
            sr, "parse_colab_sessions", side_effect=fake_parse_sessions
        ):
            # Matching preferred session + GPU is reused without stopping or creating.
            name, hw = sr._ensure_studio_session("L4", "studio-l4-1001", None)
            self.assertEqual((name, hw), ("studio-l4-1001", "L4"))
            self.assertEqual(state["stopped"], [])
            self.assertEqual(state["new_cmds"], [])

            # Switching GPU preserves existing L4 session (multi-GPU concurrency) and requests H100.
            name2, hw2 = sr._ensure_studio_session("H100", "studio-l4-1001", None)
            self.assertTrue(name2.startswith("studio-h100-"))
            self.assertEqual(hw2, "H100")
            self.assertEqual(state["stopped"], [])
            self.assertEqual(len(state["new_cmds"]), 1)
            self.assertIn("H100", state["new_cmds"][0])
            self.assertIn(name2, state["new_cmds"][0])

    def test_zit_recipe_graph_and_catalog_resolution(self):
        zit_recipe = {
            "id": "colab_zit_t2i",
            "family": "z_image",
            "defaults": {
                "diffusion_model": "zit_intorealism_asian_v20_fp8.safetensors",
                "text_encoder": "qwen_3_4b.safetensors",
                "vae": "ae.safetensors",
            },
            "inputs": [
                {"key": "ratio", "default": "3:4", "options": [{"value": "3:4", "width": 896, "height": 1152}]},
                {"key": "steps", "default": 8},
                {"key": "cfg", "default": 1.0},
                {"key": "shift", "default": 3.0},
                {"key": "sampler_name", "default": "euler"},
                {"key": "scheduler", "default": "simple"},
            ],
            "comfy": {
                "graph": {
                    "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
                    "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "{{text_encoder}}", "type": "lumina2", "device": "default"}},
                    "3": {"class_type": "VAELoader", "inputs": {"vae_name": "{{vae}}"}},
                    "4": {"class_type": "ModelSamplingAuraFlow", "inputs": {"model": ["1", 0], "shift": "{{shift}}"}},
                    "5": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["2", 0], "text": "{{prompt}}"}},
                    "6": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["2", 0], "text": "{{negative_prompt}}"}},
                    "7": {"class_type": "EmptySD3LatentImage", "inputs": {"width": "{{width}}", "height": "{{height}}", "batch_size": 1}},
                    "8": {"class_type": "KSampler", "inputs": {"model": ["4", 0], "seed": "{{seed}}", "steps": "{{steps}}", "cfg": "{{cfg}}", "sampler_name": "{{sampler_name}}", "scheduler": "{{scheduler}}", "positive": ["5", 0], "negative": ["6", 0], "latent_image": ["7", 0], "denoise": 1.0}},
                    "9": {"class_type": "VAEDecode", "inputs": {"samples": ["8", 0], "vae": ["3", 0]}},
                    "10": {"class_type": "SaveImage", "inputs": {"images": ["9", 0], "filename_prefix": "{{prefix}}"}},
                },
                "macros": {
                    "lora_chain": {"param": "loras", "base_ref": ["1", 0], "node_id_start": 100},
                },
            },
        }
        g = sr.compile_comfy_graph(
            zit_recipe,
            {
                "prompt": "editorial portrait",
                "diffusion_model": "zit_beyond_reality_v30.safetensors",
                "loras": [
                    {"name": "zit_photolab_v2.safetensors", "strength": 0.6},
                    {"name": "zit_slider_age.safetensors", "strength": -0.6},
                ],
                "steps": 10,
                "shift": 3.0,
            },
            seed=99,
            prefix="zit_test",
        )
        self.assertEqual(g["2"]["inputs"]["type"], "lumina2")
        self.assertEqual(g["7"]["inputs"]["width"], 896)
        self.assertEqual(g["7"]["inputs"]["height"], 1152)
        self.assertEqual(g["4"]["inputs"]["shift"], 3.0)
        self.assertEqual(g["4"]["inputs"]["model"], ["101", 0])
        self.assertEqual(g["101"]["inputs"]["lora_name"], "zit_slider_age.safetensors")
        self.assertAlmostEqual(g["101"]["inputs"]["strength_model"], -0.6)

        req = sr.extract_required_assets(g)
        self.assertIn({"filename": "zit_beyond_reality_v30.safetensors", "subdir": "diffusion_models"}, req)
        self.assertIn({"filename": "qwen_3_4b.safetensors", "subdir": "text_encoders"}, req)
        self.assertIn({"filename": "ae.safetensors", "subdir": "vae"}, req)
        self.assertIn({"filename": "zit_slider_age.safetensors", "subdir": "loras"}, req)

        idx_path = os.path.join(sr.DEFAULT_ASSET_HUB_DIR, "catalog", "index.json")
        if os.path.exists(idx_path):
            idx = sr.load_catalog_index(sr.DEFAULT_ASSET_HUB_DIR)
            expected = [
                ("z_image_turbo_bf16.safetensors", "diffusion_models"),
                ("ZIT-现实主义intorealism_zitV30.safetensors", "diffusion_models"),
                ("zit_intorealism_asian_v20_fp8.safetensors", "diffusion_models"),
                ("Z-image-ZiT-moodyRealMix_zitV1-fp8.safetensors", "diffusion_models"),
                ("zit_beyond_reality_v30.safetensors", "diffusion_models"),
                ("qwen_3_4b.safetensors", "text_encoders"),
                ("ae.safetensors", "vae"),
                ("zit_photolab_v2.safetensors", "loras"),
                ("zit_chiaroscuro_lighting.safetensors", "loras"),
                ("zit_slider_age.safetensors", "loras"),
            ]
            for fn, subdir in expected:
                r = sr.resolve_asset_source(idx, fn, fallback_subdir=subdir)
                self.assertIsNotNone(r, f"missing catalog asset: {fn}")
                self.assertEqual(r["subdir"], subdir, f"bad subdir for {fn}: {r}")
                self.assertTrue(r["remote_url"] or r["gdrive_paths"], f"no Tier 1/2 source for {fn}: {r}")

    def test_colab_exec_streaming_kills_hung_disconnect_and_retries(self):
        attempts = {"n": 0}
        restarts = []
        real_popen = subprocess.Popen
        warnings = []

        def fake_popen(cmd, **kwargs):
            attempts["n"] += 1
            if attempts["n"] == 1:
                script = (
                    "import time, sys\n"
                    "print('RuntimeError: Connection was lost.', flush=True)\n"
                    "time.sleep(60)\n"
                )
            else:
                script = "print('OUTPUT_FILE:ok.png', flush=True)\n"
            return real_popen([sys.executable, "-c", script], **{k: v for k, v in kwargs.items() if k != "env"}, env=os.environ.copy())

        def fake_restart(cmd, **_kwargs):
            restarts.append(cmd)
            return subprocess.CompletedProcess(cmd, 0, stdout="", stderr="")

        t0 = sr.time.monotonic()
        with mock.patch.object(sr.subprocess, "Popen", side_effect=fake_popen), \
             mock.patch.object(sr, "_run_colab", side_effect=fake_restart), \
             mock.patch.object(sr.time, "sleep"), \
             mock.patch.object(sr, "emit", side_effect=lambda ev, **kw: warnings.append((ev, kw))):
            lines = sr._run_colab_exec_streaming(
                "studio-l4-test",
                "/tmp/nonexistent.py",
                None,
                overall_timeout=30,
                idle_timeout=15,
                retries=1,
            )
        elapsed = sr.time.monotonic() - t0
        self.assertLess(elapsed, 8.0)
        self.assertEqual(attempts["n"], 2)
        self.assertEqual(restarts, [["restart-kernel", "-s", "studio-l4-test"]])
        self.assertEqual(lines, ["OUTPUT_FILE:ok.png"])
        self.assertTrue(any(ev == "warning" for ev, _ in warnings))

    def test_migrate_gdrive_catalog_update_and_path_mapping(self):
        ol_src, mnt_fb = sr._resolve_openlist_source("quark_ai_pool/01_Models/loras/z_image/a.safetensors")
        self.assertEqual(ol_src, "openlist:quark/AI生图资产库/01_Models/loras/z_image/a.safetensors")
        self.assertEqual(mnt_fb, "/mnt/quark/quark/AI生图资产库/01_Models/loras/z_image/a.safetensors")

        env = sr.build_rclone_env({
            "ALL_PROXY": "socks5h://127.0.0.1:10808",
            "HTTP_PROXY": "http://127.0.0.1:10808",
            "PATH": "/usr/bin",
        })
        self.assertNotIn("ALL_PROXY", env)
        self.assertEqual(env["HTTP_PROXY"], "http://127.0.0.1:10808")
        self.assertIn("127.0.0.1", env["NO_PROXY"])

        self.assertEqual(
            sr.parse_rclone_progress("Transferred: 45.000 MiB / 100.000 MiB, 45%, 18.2 MiB/s, ETA 3s"),
            (45, "18.2 MiB/s"),
        )

        with tempfile.TemporaryDirectory() as td:
            cat_dir = os.path.join(td, "catalog")
            os.makedirs(cat_dir, exist_ok=True)
            idx_path = os.path.join(cat_dir, "index.json")
            yaml_path = os.path.join(cat_dir, "models.yaml")
            sample_idx = {
                "schema_version": 1,
                "generated_at": "old",
                "models": [
                    {
                        "id": "z_image__lora__zit_mystic_xxx_v5",
                        "canonical_filename": "ZIT-Mystic-XXX-V5.safetensors",
                        "family": "z_image",
                        "role": "lora",
                        "preferred_source": "tier3_quark",
                        "notes": "keep note",
                        "sources": {"remote_url": None, "gdrive": [], "quark": ["quark_ai_pool/01_Models/loras/z_image/ZIT-Mystic-XXX-V5.safetensors"]},
                    }
                ],
            }
            with open(idx_path, "w", encoding="utf-8") as f:
                json.dump(sample_idx, f)
            import yaml
            with open(yaml_path, "w", encoding="utf-8") as f:
                yaml.safe_dump(sample_idx, f, sort_keys=False, allow_unicode=True)

            ok = sr.update_catalog_gdrive_entry(td, "z_image__lora__zit_mystic_xxx_v5", "ZIT-Mystic-XXX-V5.safetensors", "zit_loras/ZIT-Mystic-XXX-V5.safetensors")
            self.assertTrue(ok)

            with open(idx_path, "r", encoding="utf-8") as f:
                new_idx = json.load(f)
            m = new_idx["models"][0]
            self.assertEqual(m["preferred_source"], "tier2_gdrive")
            self.assertEqual(m["sources"]["gdrive"], ["zit_loras/ZIT-Mystic-XXX-V5.safetensors"])
            self.assertEqual(m["notes"], "keep note")

            with open(yaml_path, "r", encoding="utf-8") as f:
                new_yaml = yaml.safe_load(f)
            self.assertEqual(new_yaml["models"][0]["preferred_source"], "tier2_gdrive")
            self.assertEqual(new_yaml["models"][0]["sources"]["gdrive"], ["zit_loras/ZIT-Mystic-XXX-V5.safetensors"])

    def test_gdrive_target_rel_for_asset_matches_go_mapping(self):
        cases = [
            ("lora", "z_image", "a.safetensors", "zit_loras/a.safetensors"),
            ("lora", "krea2", "b.safetensors", "krea2_loras/b.safetensors"),
            ("lora", "qwen_image_2.1", "c.safetensors", "qwen21_loras/c.safetensors"),
            ("lora", "moss_image", "d.safetensors", "moss_loras/d.safetensors"),
            ("lora", "flux2_klein", "e.safetensors", "f2k_loras/e.safetensors"),
            ("diffusion_model", "z_image", "m1.safetensors", "zit_models/m1.safetensors"),
            ("checkpoint", "krea2", "m2.safetensors", "krea2_models/m2.safetensors"),
            ("diffusion_model", "qwen_image_2.1", "m3.safetensors", "qwen21_models/m3.safetensors"),
            ("diffusion_model", "moss_image", "m4.safetensors", "moss_models/m4.safetensors"),
            ("diffusion_model", "flux2_klein", "m5.safetensors", "f2k_models/m5.safetensors"),
            ("model_other", "z_image", "o1.safetensors", "zit_models/o1.safetensors"),
            ("text_encoder", "z_image", "t1.safetensors", "zit_text_encoders/t1.safetensors"),
            ("llm_vlm", "moss_image", "t2.safetensors", "moss_text_encoders/t2.safetensors"),
            ("text_encoder", "flux2_klein", "t3.safetensors", "f2k_text_encoders/t3.safetensors"),
            ("text_encoder", "krea2", "t4.safetensors", "krea2_text_encoders/t4.safetensors"),
            ("vae", "moss_image", "v1.safetensors", "vae/v1.safetensors"),
            ("upscaler", "unknown", "u1.pth", "upscale_models/u1.pth"),
        ]
        for role, fam, fn, expected in cases:
            self.assertEqual(sr.gdrive_target_rel_for_asset(role, fam, fn), expected)

    def test_bootstrap_script_restarts_comfy_on_missing_or_new_nodes(self):
        graph = {
            "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "m.safetensors"}},
            "6": {"class_type": "SpectrumMOSSImageAdaptive", "inputs": {"model": ["1", 0]}},
            "7": {"class_type": "UNETLoader", "inputs": {"unet_name": "m2.safetensors"}},
        }
        req_nodes = sr.extract_required_node_types(graph)
        self.assertEqual(req_nodes, ["SpectrumMOSSImageAdaptive", "UNETLoader"])

        script = sr._generate_remote_bootstrap_script(
            custom_nodes=["https://github.com/Rkkss/ComfyUI-Spectrum-MOSS.git"],
            tier1_assets=[],
            tier3_assets=[],
            has_gdrive_manifest=False,
            has_hf_token=False,
            unload_before=True,
            required_node_types=req_nodes,
        )
        compile(script, "<remote_bootstrap>", "exec")
        self.assertIn('"required_node_types": ["SpectrumMOSSImageAdaptive", "UNETLoader"]', script)
        self.assertIn("def missing_required_nodes():", script)
        self.assertIn("def stop_comfy_server(is_up_fn):", script)
        self.assertIn('print("STAGE:restarting_comfy", flush=True)', script)
        self.assertIn("ensure_comfy_server(installed_new_nodes=installed_new_nodes)", script)
        self.assertIn('if CFG.get("unload_before") and not restarted:', script)

    def test_run_colab_job_migrates_tier3_quark_to_gdrive_instead_of_upload(self):
        recipe = {
            "id": "colab_krea2_t2i",
            "family": "krea2",
            "engine": "colab_comfy",
            "defaults": {"diffusion_model": "krea2_turbo.safetensors", "loras": []},
            "inputs": [{"key": "diffusion_model", "default": "krea2_turbo.safetensors"}],
            "comfy": {
                "graph": {
                    "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{diffusion_model}}"}},
                    "2": {"class_type": "LoraLoaderModelOnly", "inputs": {"model": ["1", 0], "lora_name": "breast胸膛.safetensors", "strength_model": 0.7}},
                }
            },
        }
        index_doc = {
            "models": [
                {
                    "id": "krea2__model__turbo",
                    "canonical_filename": "krea2_turbo.safetensors",
                    "family": "krea2",
                    "role": "diffusion_model",
                    "preferred_source": "tier1_url",
                    "verified_download_url": "https://example.com/krea2.safetensors",
                    "size_bytes": 1000,
                    "sources": {"gdrive": [], "quark": []},
                },
                {
                    "id": "krea2__lora__breast",
                    "canonical_filename": "breast胸膛.safetensors",
                    "family": "krea2",
                    "role": "lora",
                    "preferred_source": "tier3_quark",
                    "size_bytes": 10088216,
                    "sources": {
                        "gdrive": [],
                        "quark": ["quark_ai_pool/01_Models/loras/krea2/breast胸膛.safetensors"],
                    },
                },
            ],
            "download_sources": {},
        }
        mig_calls = []
        manifest_assets = []
        colab_calls = []

        class _StopAfterManifest(RuntimeError):
            pass

        def fake_mig(**kwargs):
            mig_calls.append(kwargs)
            return {"target_gdrive_path": kwargs["target_rel"], "size_bytes": 10088216, "skipped": False}

        def fake_manifest(t2_list, _log_fp):
            manifest_assets.extend(t2_list)
            raise _StopAfterManifest("stop_before_exec")

        with tempfile.TemporaryDirectory() as td:
            spec = {
                "job_id": "sjob_test",
                "recipe": recipe,
                "params": {},
                "out_dir": os.path.join(td, "out"),
                "log_path": os.path.join(td, "runner.log"),
                "gpu_type": "L4",
                "asset_hub_dir": td,
            }
            with mock.patch.object(sr, "load_catalog_index", return_value=index_doc), \
                 mock.patch.object(sr, "_migrate_quark_to_gdrive_core", side_effect=fake_mig), \
                 mock.patch.object(sr, "_ensure_studio_session", return_value=("studio-l4-test", "L4")), \
                 mock.patch.object(sr, "_build_gdrive_manifest_for_assets", side_effect=fake_manifest), \
                 mock.patch.object(sr, "_run_colab", side_effect=lambda *a, **k: colab_calls.append(a)), \
                 mock.patch.object(sr, "emit"), \
                 self.assertRaises(SystemExit):
                sr.run_colab_job(spec)

        self.assertEqual(len(mig_calls), 1)
        self.assertEqual(mig_calls[0]["filename"], "breast胸膛.safetensors")
        self.assertEqual(mig_calls[0]["target_rel"], "krea2_loras/breast胸膛.safetensors")
        self.assertEqual(mig_calls[0]["asset_id"], "krea2__lora__breast")
        self.assertFalse(mig_calls[0]["emit_progress"])
        self.assertEqual(len(manifest_assets), 1)
        self.assertEqual(manifest_assets[0]["filename"], "breast胸膛.safetensors")
        self.assertEqual(manifest_assets[0]["gdrive_paths"], ["krea2_loras/breast胸膛.safetensors"])
        self.assertFalse(any("grock_tier3" in str(c) for c in colab_calls))

    def test_vlm_mmproj_pairing_and_thinking_strip(self):
        self.assertEqual(
            sr.strip_thinking_tags("<think>internal thoughts</think>\n```\n\"sunlit silk dress\"\n```"),
            "sunlit silk dress",
        )
        self.assertEqual(
            sr.strip_thinking_tags("portrait by window<think>unclosed tail"),
            "portrait by window",
        )

        idx_path = os.path.join(sr.DEFAULT_ASSET_HUB_DIR, "catalog", "index.json")
        if os.path.exists(idx_path):
            doc = sr.load_catalog_index(sr.DEFAULT_ASSET_HUB_DIR)
            non_mm = [
                m for m in doc.get("models", [])
                if m.get("role") == "llm_vlm" and "mmproj" not in (m.get("canonical_filename") or "").lower()
            ]
            self.assertGreater(len(non_mm), 0)
            for m in non_mm:
                mm = sr.pair_vlm_mmproj(m["canonical_filename"], doc)
                self.assertIn("mmproj", mm.lower())
                self.assertIsNotNone(sr.resolve_asset_source(doc, mm))

    def test_remote_llama_reverse_and_comfy_stop_vlm_compile(self):
        boot = sr._generate_remote_bootstrap_script([], [], [], False, False, True, ["UNETLoader"])
        compile(boot, "<remote_boot_with_vlm_stop>", "exec")
        self.assertIn("def stop_llama_server():", boot)
        self.assertIn('print("STAGE:stopping_vlm", flush=True)', boot)
        self.assertIn("stop_llama_server()", boot)

        rev = sr._generate_remote_llama_reverse_script(
            model_asset={"filename": "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf", "url": "https://example.com/m.gguf", "requires_hf_token": False},
            mmproj_asset={"filename": "mmproj-Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-BF16.gguf", "url": "https://example.com/mm.gguf", "requires_hf_token": False},
            image_remote_path="/tmp/grock_rev_img.jpg",
            instruction="describe this image",
            has_gdrive_manifest=False,
            has_hf_token=False,
            idle_timeout_sec=180,
        )
        compile(rev, "<remote_llama_reverse>", "exec")
        self.assertIn("127.0.0.1", rev)
        self.assertIn("8189", rev)
        self.assertIn('"enable_thinking": False', rev)
        self.assertIn("grock_llama_watchdog.py", rev)
        self.assertIn("180", rev)
        self.assertIn("time.time() + 240", rev)
        self.assertIn("timeout=300", rev)
        self.assertIn("/free", rev)

    def test_cmd_colab_reverse_prompt_emits_stage_and_result(self):
        with tempfile.TemporaryDirectory() as td:
            img_path = os.path.join(td, "sample.jpg")
            with open(img_path, "wb") as f:
                f.write(b"\xff\xd8\xff\xe0dummyjpeg")
            spec_path = os.path.join(td, "spec.json")
            with open(spec_path, "w", encoding="utf-8") as f:
                json.dump({
                    "image_path": img_path,
                    "model": "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf",
                    "instruction": "describe",
                    "gpu_type": "L4",
                    "session_name": "studio-l4-test",
                    "asset_hub_dir": td,
                    "log_path": os.path.join(td, "rev.log"),
                }, f)

            index_doc = {
                "models": [
                    {
                        "id": "vlm_m",
                        "canonical_filename": "Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-Q4_K_M.gguf",
                        "family": "utility_vlm_tagger",
                        "role": "llm_vlm",
                        "preferred_source": "tier1_url",
                        "verified_download_url": "https://example.com/m.gguf",
                        "size_bytes": 5000000000,
                        "sources": {"gdrive": [], "quark": []},
                    },
                    {
                        "id": "vlm_mm",
                        "canonical_filename": "mmproj-Qwen3.5-9B-Uncensored-HauhauCS-Aggressive-BF16.gguf",
                        "family": "utility_vlm_tagger",
                        "role": "llm_vlm",
                        "preferred_source": "tier1_url",
                        "verified_download_url": "https://example.com/mm.gguf",
                        "size_bytes": 800000000,
                        "sources": {"gdrive": [], "quark": []},
                    },
                ],
                "download_sources": {},
            }
            events = []

            def fake_exec(sess_name, script_path, log_fp, on_line=None, **_kwargs):
                if on_line:
                    on_line("STAGE:inferring_hot")
                return ['REVERSE_RESULT_JSON:{"text": "<think>plan</think>warm golden sunlight portrait", "hot_hit": true}']

            with mock.patch.object(sr, "load_catalog_index", return_value=index_doc), \
                 mock.patch.object(sr, "_ensure_studio_session", return_value=("studio-l4-test", "L4")), \
                 mock.patch.object(sr, "_run_colab"), \
                 mock.patch.object(sr, "_run_colab_exec_streaming", side_effect=fake_exec), \
                 mock.patch.object(sr, "emit", side_effect=lambda ev, **kw: events.append((ev, kw))):
                sr.cmd_colab_reverse_prompt(spec_path)

            rev_evs = [kw for ev, kw in events if ev == "reverse_result"]
            self.assertEqual(len(rev_evs), 1)
            self.assertEqual(rev_evs[0]["prompt"], "warm golden sunlight portrait")
            self.assertTrue(rev_evs[0]["hot_hit"])
            self.assertEqual(rev_evs[0]["session_name"], "studio-l4-test")
            self.assertTrue(any(ev == "lease_update" and kw.get("loaded_family") == "vlm_reverse" for ev, kw in events))
            self.assertTrue(any(ev == "stage" and "热驻留" in kw.get("label", "") for ev, kw in events))

    def test_colab_log_has_recent_503_and_ensure_session_reports_503(self):
        with tempfile.TemporaryDirectory() as td:
            log_path = os.path.join(td, "colab.log")
            now = time.time()
            old_ts = time.strftime("%Y-%m-%d %H:%M:%S", time.localtime(now - 600))
            cur_ts = time.strftime("%Y-%m-%d %H:%M:%S", time.localtime(now))
            with open(log_path, "w", encoding="utf-8") as f:
                f.write(f"{old_ts},100 - colab_cli.client - DEBUG - Response: 503 Service Unavailable\n")
            self.assertFalse(sr._colab_log_has_recent_503(now - 5, log_path=log_path))

            with open(log_path, "a", encoding="utf-8") as f:
                f.write(f"{cur_ts},250 - colab_cli.client - DEBUG - Response: 503 Service Unavailable\n")
            self.assertTrue(sr._colab_log_has_recent_503(now - 5, log_path=log_path))

            def fake_run_colab(args, **_kwargs):
                if args and args[0] == "sessions":
                    return sr.subprocess.CompletedProcess(["colab"], 0, stdout="No active sessions", stderr="")
                return sr.subprocess.CompletedProcess(["colab"], 124, stdout="", stderr="colab timed out after 180s")

            with mock.patch.dict(os.environ, {"COLAB_CLI_LOG_PATH": log_path}), \
                 mock.patch.object(sr, "_run_colab", side_effect=fake_run_colab), \
                 mock.patch.object(sr, "emit"), \
                 mock.patch.object(sr.time, "sleep"), \
                 self.assertRaises(RuntimeError) as ctx:
                sr._ensure_studio_session("L4", "", None)

            msg = str(ctx.exception)
            self.assertIn("503", msg)
            self.assertIn("繁忙", msg)

    def test_remote_llama_enhance_script_compile_and_hot_reuse(self):
        enh = sr._generate_remote_llama_enhance_script(
            model_asset={"filename": "Qwen-Image-2.1-PE-T2I.Q5_K_S.gguf", "url": "https://example.com/pe.gguf", "requires_hf_token": False},
            system_prompt="You are a prompt enhancer",
            user_message="girl under lantern",
            has_gdrive_manifest=False,
            has_hf_token=False,
            idle_timeout_sec=180,
        )
        compile(enh, "<remote_llama_enhance>", "exec")
        self.assertIn('"mode": "enhance"', enh)
        self.assertIn("if mmproj_path:", enh)
        self.assertIn('cur_state.get("model") == model_name', enh)
        self.assertIn("save_mmproj = cur_mmproj", enh)
        self.assertIn("ENHANCE_RESULT_JSON:", enh)

    def test_cmd_colab_enhance_prompt_emits_stage_and_result(self):
        with tempfile.TemporaryDirectory() as td:
            spec_path = os.path.join(td, "enh_spec.json")
            with open(spec_path, "w", encoding="utf-8") as f:
                json.dump({
                    "model": "Qwen-Image-2.1-PE-T2I.Q5_K_S.gguf",
                    "system_prompt": "enhance prompt",
                    "user_message": "raw prompt",
                    "gpu_type": "T4",
                    "session_name": "studio-t4-hot",
                    "asset_hub_dir": td,
                    "log_path": os.path.join(td, "enh.log"),
                }, f)

            index_doc = {
                "models": [
                    {
                        "id": "pe_t2i",
                        "canonical_filename": "Qwen-Image-2.1-PE-T2I.Q5_K_S.gguf",
                        "family": "qwen_image_2.1",
                        "role": "model_other",
                        "preferred_source": "tier1_url",
                        "verified_download_url": "https://example.com/pe.gguf",
                        "size_bytes": 6310000000,
                        "sources": {"gdrive": [], "quark": []},
                    }
                ],
                "download_sources": {},
            }
            events = []

            def fake_exec(sess_name, script_path, log_fp, on_line=None, **_kwargs):
                if on_line:
                    on_line("STAGE:inferring_hot")
                return ['ENHANCE_RESULT_JSON:{"text": "<think>notes</think>cinematic silk lantern portrait", "hot_hit": true}']

            with mock.patch.object(sr, "load_catalog_index", return_value=index_doc), \
                 mock.patch.object(sr, "_ensure_studio_session", return_value=("studio-t4-hot", "T4")), \
                 mock.patch.object(sr, "_run_colab"), \
                 mock.patch.object(sr, "_run_colab_exec_streaming", side_effect=fake_exec), \
                 mock.patch.object(sr, "emit", side_effect=lambda ev, **kw: events.append((ev, kw))):
                sr.cmd_colab_enhance_prompt(spec_path)

            enh_evs = [kw for ev, kw in events if ev == "enhance_result"]
            self.assertEqual(len(enh_evs), 1)
            self.assertEqual(enh_evs[0]["prompt"], "cinematic silk lantern portrait")
            self.assertTrue(enh_evs[0]["hot_hit"])
            self.assertEqual(enh_evs[0]["session_name"], "studio-t4-hot")
            self.assertTrue(any(ev == "stage" and "润色" in kw.get("label", "") for ev, kw in events))

    def test_ensure_session_reports_412_and_download_progress_and_kernel_restart(self):
        class FakeProc:
            def __init__(self, rc=0, stdout="", stderr=""):
                self.returncode = rc
                self.stdout = stdout
                self.stderr = stderr

        with tempfile.TemporaryDirectory() as td:
            log_path = os.path.join(td, "colab.log")
            with open(log_path, "w", encoding="utf-8") as lf:
                lf.write("2026-12-16 Response: 412 Precondition Failed TooManyAssignments\n")
            self.assertTrue(sr._colab_log_has_recent_http(time.time(), "412", log_path=log_path))

        def fake_colab_412(cmd, **_kwargs):
            if cmd[0] == "sessions":
                return FakeProc(stdout="studio-l4-1001 m-1 L4\n")
            if cmd[0] == "new":
                return FakeProc(rc=1, stderr="Error: TooManyAssignments HTTP 412")
            return FakeProc()

        with mock.patch.object(sr, "_run_colab", side_effect=fake_colab_412), \
             mock.patch.object(sr, "parse_colab_sessions", return_value=[{
                 "name": "studio-l4-1001", "endpoint": "m-1", "hardware": "L4",
                 "shape": "Standard", "variant": "GPU", "studioManaged": True,
             }]):
            with self.assertRaises(RuntimeError) as ctx:
                sr._ensure_studio_session("T4", "", None)
            self.assertIn("412", str(ctx.exception))
            self.assertIn("并发", str(ctx.exception))

        lbl_gb = sr._format_download_progress_label("DOWNLOAD_PROGRESS:model.safetensors:5120.0:10240.0:20.0")
        self.assertEqual(lbl_gb, "拉取 model.safetensors (5.0/10.0 GB · 20.0 MB/s)…")
        lbl_mb = sr._format_download_progress_label("DOWNLOAD_PROGRESS:lora.safetensors:256.0:512.0:16.5")
        self.assertEqual(lbl_mb, "拉取 lora.safetensors (256/512 MB · 16.5 MB/s)…")

        restarts = []

        def fake_restart(cmd, **_kwargs):
            restarts.append(cmd)
            return FakeProc()

        with mock.patch.object(
            sr,
            "_run_colab_exec_once",
            side_effect=RuntimeError("Colab 长时间无输出响应 (0.05s)"),
        ), mock.patch.object(sr, "_run_colab", side_effect=fake_restart):
            with self.assertRaises(RuntimeError):
                sr._run_colab_exec_streaming(
                    "studio-t4-58114",
                    "/tmp/dummy.py",
                    None,
                    idle_timeout=1,
                    retries=0,
                )
        self.assertEqual(restarts, [["restart-kernel", "-s", "studio-t4-58114"]])

        boot_py = sr._generate_remote_bootstrap_script([], [], [], False, False, True)
        self.assertIn("aria_run_with_heartbeat", boot_py)
        self.assertIn("ensure_disk_space", boot_py)
        self.assertIn("DOWNLOAD_PROGRESS:", boot_py)

        llama_py = sr._generate_remote_llama_script(
            "reverse",
            {"filename": "vlm.gguf", "subdir": "llm"},
            None,
            "/tmp/ref.png",
            "describe",
            "",
            "",
            False,
            False,
        )
        self.assertIn("ensure_vlm_disk_space", llama_py)
        self.assertIn("DOWNLOAD_PROGRESS:", llama_py)

    def test_new_compiler_capabilities_custom_dims_dual_lora_and_windows_paths(self):
        # 1. Windows backslash normalization + fallback_subdir override
        idx = {
            "models": [
                {
                    "id": "m_win",
                    "canonical_filename": "moody_v1.safetensors",
                    "family": "krea2",
                    "role": "lora",
                    "sources": {"remote_url": "https://example.com/moody_v1.safetensors"},
                },
                {
                    "id": "m_svr",
                    "canonical_filename": "seedvr2_ema_3b_fp8_e4m3fn.safetensors",
                    "family": "seedvr2",
                    "role": "upscaler",
                    "sources": {"gdrive": ["upscale/seedvr2_ema_3b_fp8_e4m3fn.safetensors"]},
                },
            ],
            "download_sources": {
                "seedvr2_ema_3b_fp8_e4m3fn.safetensors": {
                    "subdir": "upscale_models",
                    "role": "upscaler",
                }
            },
        }
        r1 = sr.resolve_asset_source(idx, r"Krea2\风格LoRA\moody_v1.safetensors", fallback_subdir="loras")
        self.assertIsNotNone(r1)
        self.assertEqual(r1["canonical_filename"], "moody_v1.safetensors")
        self.assertEqual(r1["subdir"], "loras")
        r2 = sr.resolve_asset_source(idx, "seedvr2_ema_3b_fp8_e4m3fn.safetensors", fallback_subdir="diffusion_models")
        self.assertIsNotNone(r2)
        self.assertEqual(r2["subdir"], "diffusion_models")

        # 2. Custom resolution snapping + img2img_start_step + dual model_and_clip LoRA + targeted lora_chains
        ideogram_style = {
            "id": "colab_ideogram46",
            "defaults": {
                "diffusion_model": "ideogram_4.6_int8_convrot.safetensors",
                "text_encoder": "qwen_3_4b.safetensors",
                "vae": "ae.safetensors",
            },
            "inputs": [
                {"key": "ratio", "default": "custom", "options": [{"value": "custom", "label": "custom"}]},
                {"key": "custom_width", "default": 1000},
                {"key": "custom_height", "default": 140},
                {"key": "steps", "default": 8},
                {"key": "denoise", "default": 0.75},
            ],
            "comfy": {
                "graph": {
                    "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{diffusion_model}}"}},
                    "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "{{text_encoder}}", "type": "lumina2"}},
                    "3": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["2", 0], "text": "{{prompt}}"}},
                    "4": {"class_type": "EmptyLatentImage", "inputs": {"width": "{{width}}", "height": "{{height}}"}},
                    "5": {"class_type": "KSamplerAdvanced", "inputs": {"model": ["1", 0], "positive": ["3", 0], "start_at_step": "{{img2img_start_step}}"}},
                    "11": {"class_type": "KSampler", "inputs": {"model": ["1", 0], "seed": "{{seed_plus_1}}"}},
                },
                "macros": {
                    "lora_chains": [
                        {
                            "param": "loras",
                            "base_ref": ["1", 0],
                            "clip_ref": ["2", 0],
                            "mode": "model_and_clip",
                            "node_id_start": 100,
                        },
                        {
                            "param": "loras_pass2",
                            "follow_node_input": {"node": "11", "input": "model"},
                            "target_nodes": ["11"],
                            "node_id_start": 120,
                        },
                    ]
                },
            },
        }
        g_ideo = sr.compile_comfy_graph(
            ideogram_style,
            {
                "prompt": "poster typo",
                "loras": [{"name": "style.safetensors", "strength": 1.4, "strength_clip": -0.5}],
                "loras_pass2": [{"name": "detail.safetensors", "strength": 0.45}],
            },
            seed=42,
            prefix="ideo",
        )
        self.assertEqual(g_ideo["4"]["inputs"]["width"], 992)
        self.assertEqual(g_ideo["4"]["inputs"]["height"], 512)
        self.assertEqual(g_ideo["5"]["inputs"]["start_at_step"], 2)
        self.assertEqual(g_ideo["100"]["class_type"], "LoraLoader")
        self.assertEqual(g_ideo["100"]["inputs"]["strength_model"], 1.4)
        self.assertEqual(g_ideo["100"]["inputs"]["strength_clip"], -0.5)
        self.assertEqual(g_ideo["3"]["inputs"]["clip"], ["100", 1])
        self.assertEqual(g_ideo["5"]["inputs"]["model"], ["100", 0])
        self.assertEqual(g_ideo["11"]["inputs"]["model"], ["120", 0])
        self.assertEqual(g_ideo["120"]["inputs"]["model"], ["100", 0])

        # 3. F2K reference_latent_chain macro
        f2k_recipe = {
            "id": "colab_f2k_klein",
            "defaults": {"diffusion_model": "F2K-9b-kleinova_30_fp8.safetensors"},
            "inputs": [{"key": "ratio", "default": "1:1", "options": [{"value": "1:1", "width": 1024, "height": 1024}]}],
            "comfy": {
                "graph": {
                    "3": {"class_type": "VAELoader", "inputs": {"vae_name": "flux2-vae.safetensors"}},
                    "4": {"class_type": "CLIPTextEncode", "inputs": {"text": "{{prompt}}"}},
                    "5": {"class_type": "CLIPTextEncode", "inputs": {"text": ""}},
                    "7": {"class_type": "CFGGuider", "inputs": {"positive": ["4", 0], "negative": ["5", 0]}},
                },
                "macros": {
                    "image_list": {
                        "param": "images",
                        "scale_mode": "reference_latent_chain",
                        "guider_node": "7",
                        "vae_ref": ["3", 0],
                        "pos_ref": ["4", 0],
                        "neg_ref": ["5", 0],
                        "node_id_start": 200,
                    }
                },
            },
        }
        gf = sr.compile_comfy_graph(f2k_recipe, {"prompt": "f2k"}, seed=11, prefix="f2k", remote_images=["a.png", "b.png"])
        self.assertEqual(gf["200"]["inputs"]["image"], "a.png")
        self.assertEqual(gf["205"]["inputs"]["image"], "b.png")
        self.assertEqual(gf["208"]["class_type"], "ReferenceLatent")
        self.assertEqual(gf["7"]["inputs"]["positive"], ["208", 0])
        self.assertEqual(gf["7"]["inputs"]["negative"], ["209", 0])

        # 4. Inpaint/Outpaint cases + single_image placeholders + bootstrap .pth cleanup
        inpaint_recipe = {
            "id": "colab_inpaint_outpaint",
            "inputs": [],
            "comfy": {
                "graph": {
                    "4": {"class_type": "LoadImage", "inputs": {"image": "{{source_image}}"}},
                    "20": {"class_type": "LoadImage", "inputs": {"image": "{{mask_image}}"}},
                    "22": {"class_type": "WeVisOneDetect", "inputs": {"query": "{{mask_prompt}}"}},
                    "24": {"class_type": "ImagePadForOutpaint", "inputs": {"left": "{{pad_left}}"}},
                    "25": {"class_type": "GrowMask", "inputs": {"mask": ["20", 0]}},
                },
                "macros": {
                    "conditional": [
                        {
                            "param": "edit_mode",
                            "cases": {
                                "hand_mask": {"remove_nodes": ["22", "24"], "patch_nodes": {"25": {"inputs": {"mask": ["20", 0]}}}},
                                "auto_mask": {"remove_nodes": ["20", "24"], "patch_nodes": {"25": {"inputs": {"mask": ["22", 0]}}}},
                                "outpaint": {"remove_nodes": ["20", "22"], "patch_nodes": {"25": {"inputs": {"mask": ["24", 1]}}}},
                            },
                        }
                    ]
                },
            },
        }
        gi_hand = sr.compile_comfy_graph(
            inpaint_recipe,
            {"edit_mode": "hand_mask"},
            seed=5,
            prefix="ih",
            remote_single_images={"source_image": "src.png", "mask_image": "msk.png"},
        )
        self.assertEqual(gi_hand["4"]["inputs"]["image"], "src.png")
        self.assertEqual(gi_hand["20"]["inputs"]["image"], "msk.png")
        self.assertNotIn("22", gi_hand)
        self.assertNotIn("24", gi_hand)

        gi_out = sr.compile_comfy_graph(
            inpaint_recipe,
            {"edit_mode": "outpaint", "pad_left": 128},
            seed=5,
            prefix="io",
            remote_single_images={"source_image": "src.png"},
        )
        self.assertNotIn("20", gi_out)
        self.assertNotIn("22", gi_out)
        self.assertEqual(gi_out["24"]["inputs"]["left"], 128)
        self.assertEqual(gi_out["25"]["inputs"]["mask"], ["24", 1])

        boot_py = sr._generate_remote_bootstrap_script([], [], [], False, False, True, min_free_gb=48.0)
        self.assertIn(".pth", boot_py)
        self.assertIn("48.0", boot_py)

    def test_flux3_klein_reference_multi_latent_and_defensive_megapixels(self):
        base_graph = {
            "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
            "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "{{text_encoder}}", "type": "flux3", "device": "default"}},
            "3": {"class_type": "VAELoader", "inputs": {"vae_name": "{{vae}}"}},
            "4": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["2", 0], "text": "{{prompt}}"}},
            "5": {"class_type": "ConditioningZeroOut", "inputs": {"conditioning": ["4", 0]}},
            "7": {"class_type": "BasicGuider", "inputs": {"model": ["1", 0], "conditioning": ["4", 0]}},
            "20": {
                "class_type": "ReferenceMultiLatent",
                "inputs": {
                    "positive": ["4", 0],
                    "negative": ["5", 0],
                    "vae": ["3", 0],
                    "resolution": "resize",
                },
            },
        }
        macros = {
            "conditional": [
                {
                    "param": "images",
                    "when": "non_empty",
                    "if_true": {"patch_nodes": {"7": {"inputs": {"conditioning": ["20", 0]}}}},
                    "if_false": {"remove_nodes": ["5", "20"]},
                }
            ],
            "image_list": {
                "param": "images",
                "target_node": "20",
                "input_prefix": "images.image",
                "start_index": 0,
                "scale_mode": "none",
                "node_id_start": 200,
            },
        }
        legacy_recipe = {
            "id": "colab_flux3_klein",
            "defaults": {
                "diffusion_model": "flux3_image_klein_sd_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_4b_int8_convrot.safetensors",
                "vae": "flux2-vae.safetensors",
            },
            "inputs": [],
            "comfy": {"graph": base_graph, "macros": macros},
        }

        # Omitted resolution.megapixels under resolution=resize should be defensively auto-filled to 1.0
        g_edit = sr.compile_comfy_graph(
            legacy_recipe,
            {"prompt": "edit dress color"},
            seed=7,
            prefix="f3_edit",
            remote_images=["ref1.png"],
        )
        self.assertEqual(g_edit["7"]["inputs"]["conditioning"], ["20", 0])
        self.assertEqual(g_edit["200"]["class_type"], "LoadImage")
        self.assertEqual(g_edit["200"]["inputs"]["image"], "ref1.png")
        self.assertEqual(g_edit["20"]["inputs"]["images.image0"], ["200", 0])
        self.assertEqual(g_edit["20"]["inputs"]["resolution"], "resize")
        self.assertEqual(g_edit["20"]["inputs"]["resolution.megapixels"], 1.0)

        # Explicit resolution.megapixels should be preserved as-is
        explicit_recipe = copy.deepcopy(legacy_recipe)
        explicit_recipe["comfy"]["graph"]["20"]["inputs"]["resolution.megapixels"] = 1.5
        g_explicit = sr.compile_comfy_graph(
            explicit_recipe,
            {"prompt": "edit dress"},
            seed=8,
            prefix="f3_explicit",
            remote_images=["ref1.png"],
        )
        self.assertEqual(g_explicit["20"]["inputs"]["resolution.megapixels"], 1.5)

        # resolution == "keep resolution" (e.g. Ideogram 4.6) must NOT inject resolution.megapixels
        keep_recipe = copy.deepcopy(legacy_recipe)
        keep_recipe["comfy"]["graph"]["20"]["inputs"]["resolution"] = "keep resolution"
        g_keep = sr.compile_comfy_graph(
            keep_recipe,
            {"prompt": "keep res"},
            seed=9,
            prefix="f3_keep",
            remote_images=["ref1.png"],
        )
        self.assertNotIn("resolution.megapixels", g_keep["20"]["inputs"])

        # Pure T2I (no images) should strip nodes 5 and 20 and keep BasicGuider on node 4
        g_t2i = sr.compile_comfy_graph(
            legacy_recipe,
            {"prompt": "pure t2i"},
            seed=10,
            prefix="f3_t2i",
            remote_images=[],
        )
        self.assertNotIn("5", g_t2i)
        self.assertNotIn("20", g_t2i)
        self.assertEqual(g_t2i["7"]["inputs"]["conditioning"], ["4", 0])

    def test_live_hub_recipes_asset_filenames_resolvable(self):
        hub_idx = os.path.join(sr.DEFAULT_ASSET_HUB_DIR, "catalog", "index.json")
        if not os.path.exists(hub_idx):
            self.skipTest("live comfy-asset-hub index.json not present")
        idx = sr.load_catalog_index(sr.DEFAULT_ASSET_HUB_DIR)
        expected = [
            ("flux3_image_klein_sd_int8_convrot.safetensors", "diffusion_models"),
            ("F2K-9b-kleinova_30_fp8.safetensors", "diffusion_models"),
            ("minimax_h3_image_pruned_int8_convrot.safetensors", "diffusion_models"),
            ("qwen3vl_32b_minimax_h3_int8_convrot.safetensors", "text_encoders"),
            ("minimax_h3_image_vae_fp16.safetensors", "vae"),
            ("ideogram_4.6_int8_convrot.safetensors", "diffusion_models"),
            ("qwen3vl_8b_ideogram_4.6_magic_prompt_lora_bf16.safetensors", "loras"),
            ("seedvr2_7b_int8_convrot.safetensors", "diffusion_models"),
            ("4x-UltraSharp.pth", "upscale_models"),
            ("wevisone_vl_2b_int8_convrot.safetensors", "text_encoders"),
        ]
        for fn, fallback in expected:
            res = sr.resolve_asset_source(idx, fn, fallback_subdir=fallback)
            self.assertIsNotNone(res, f"missing asset {fn} in live hub index.json")
            self.assertEqual(res["subdir"], fallback)
            self.assertTrue(res["preferred_source"], f"no source tier for {fn}")

    def test_scail2_graph_1seg_animate_and_4seg_replace_relayvsr(self):
        scail_recipe = {
            "id": "colab_scail2_video",
            "mediaType": "video",
            "category": "video",
            "defaults": {
                "diffusion_model": "wan2.1_14B_SCAIL_2_int8_convrot.safetensors",
                "text_encoder": "umt5_xxl_fp8_e4m3fn_scaled.safetensors",
                "vae": "wan_2.1_vae.safetensors",
                "clip_vision": "clip_vision_h.safetensors",
                "sam_model": "sam3.1_multiplex_fp16.safetensors",
                "dpo_lora": "wan2.1_SCAIL_2_DPO_lora_bf16.safetensors",
                "relight_lora": "wan2.1_SCAIL_2_relight_lora_bf16.safetensors",
                "turbo_lora": "lightx2v_I2V_14B_480p_cfg_step_distill_rank64_bf16.safetensors",
                "relayvsr_model": "relayvsr_x2_lightx2v_int8_convrot.safetensors",
                "relayvsr_vae": "relayvsr_flash_vae_x2_fp32.safetensors",
            },
            "inputs": [
                {"key": "scail_mode", "default": "animate"},
                {"key": "ratio", "default": "9:16"},
                {"key": "max_seconds", "default": "5"},
                {"key": "use_relayvsr", "default": True},
                {"key": "use_turbo", "default": True},
                {"key": "use_dpo", "default": True},
                {"key": "steps", "default": 6},
                {"key": "cfg", "default": 1.0},
                {"key": "shift", "default": 5.0},
            ],
            "comfy": {"builder": "scail2_segments"},
        }

        # 1-segment animate without RelayVSR
        g1 = sr.compile_comfy_graph(
            scail_recipe,
            {"prompt": "static indoor warm light", "scail_mode": "animate", "max_seconds": "3", "use_relayvsr": False, "ratio": "9:16"},
            seed=101,
            prefix="sc1",
            remote_single_images={"source_image": "studio_src.png", "driving_video": "studio_drv.mp4"},
            media_meta={"driving_video": {"fps": 24.0, "duration_sec": 3.0, "frame_count": 72}},
        )
        # Critical fix: BasicScheduler node 6 reads ModelSamplingSD3 node 5
        self.assertEqual(g1["5"]["class_type"], "ModelSamplingSD3")
        self.assertEqual(g1["6"]["class_type"], "BasicScheduler")
        self.assertEqual(g1["6"]["inputs"]["model"], ["5", 0])
        loras_g1 = [n["inputs"]["lora_name"] for n in g1.values() if n.get("class_type") == "LoraLoaderModelOnly"]
        self.assertIn("wan2.1_SCAIL_2_DPO_lora_bf16.safetensors", loras_g1)
        self.assertIn("lightx2v_I2V_14B_480p_cfg_step_distill_rank64_bf16.safetensors", loras_g1)
        self.assertNotIn("wan2.1_SCAIL_2_relight_lora_bf16.safetensors", loras_g1)
        scail_nodes_1 = [nid for nid, n in g1.items() if n.get("class_type") == "WanSCAILToVideo"]
        self.assertEqual(scail_nodes_1, ["305"])
        self.assertFalse(any(n.get("class_type") == "ColorTransfer" for n in g1.values()))
        self.assertFalse(any(n.get("class_type") == "RelayVSRConditioning" for n in g1.values()))
        self.assertEqual(g1["471"]["class_type"], "SaveVideo")
        self.assertEqual(g1["471"]["inputs"]["format"], "mp4")
        self.assertEqual(g1["471"]["inputs"]["format.codec"], "h264")
        self.assertEqual(g1["470"]["inputs"]["images"], ["307", 0])

        # 4-segment replace with RelayVSR 2x
        g4 = sr.compile_comfy_graph(
            scail_recipe,
            {"prompt": "dancer", "scail_mode": "replace", "max_seconds": "10", "use_relayvsr": True, "ratio": "9:16"},
            seed=202,
            prefix="sc4",
            remote_single_images={"source_image": "studio_src.png", "driving_video": "studio_drv.mp4"},
            media_meta={"driving_video": {"fps": 30.0, "duration_sec": 12.0, "frame_count": 360}},
        )
        loras_g4 = [n["inputs"]["lora_name"] for n in g4.values() if n.get("class_type") == "LoraLoaderModelOnly"]
        self.assertIn("wan2.1_SCAIL_2_relight_lora_bf16.safetensors", loras_g4)
        self.assertEqual(g4["6"]["inputs"]["model"], ["5", 0])
        scail_nodes_4 = sorted(nid for nid, n in g4.items() if n.get("class_type") == "WanSCAILToVideo")
        self.assertEqual(scail_nodes_4, ["305", "325", "345", "365"])
        self.assertEqual(g4["325"]["inputs"]["previous_frames"], ["307", 0])
        self.assertEqual(g4["325"]["inputs"]["video_frame_offset"], ["305", 3])
        self.assertTrue(g4["325"]["inputs"]["replacement_mode"])
        self.assertEqual(g4["330"]["class_type"], "ColorTransfer")
        self.assertEqual(g4["330"]["inputs"]["method"], "reinhard_lab")
        self.assertEqual(g4["450"]["class_type"], "BatchImagesNode")
        self.assertEqual(len(g4["450"]["inputs"]), 4)
        self.assertEqual(g4["462"]["class_type"], "RelayVSRConditioning")
        self.assertEqual(g4["464"]["class_type"], "VSRDecode")
        self.assertEqual(g4["470"]["inputs"]["images"], ["464", 0])

    def test_minimax_h3_video_r2v_and_relayvsr_compile(self):
        self.assertEqual(sr._snap_minimax_video_frames(5), 124)
        self.assertEqual(sr._snap_minimax_video_frames(3), 73)
        self.assertEqual(sr._snap_minimax_video_frames(8), 192)

        fl2v_recipe = {
            "id": "colab_minimax_h3_video",
            "mediaType": "video",
            "defaults": {
                "diffusion_model": "minimax_h3_fl2va_pruned_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
                "vae": "minimax_h3_video_vae_int8_convrot.safetensors",
                "audio_vae": "minimax_h3_audio_vae_fp32.safetensors",
            },
            "inputs": [
                {"key": "ratio", "default": "16:9"},
                {"key": "duration_sec", "default": "5"},
                {"key": "steps", "default": 8},
                {"key": "loras", "default": [{"name": "minimax_h3_fl2v_turbo_8step_v1.0_comfyui_bf16.safetensors", "strength": 1.0}]},
            ],
            "comfy": {
                "graph": {
                    "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
                    "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "{{text_encoder}}", "type": "minimax", "device": "default"}},
                    "3": {"class_type": "VAELoader", "inputs": {"vae_name": "{{vae}}"}},
                    "4": {"class_type": "VAELoader", "inputs": {"vae_name": "{{audio_vae}}"}},
                    "20": {"class_type": "LoadImage", "inputs": {"image": "{{source_image}}"}},
                    "21": {"class_type": "LoadImage", "inputs": {"image": "{{end_image}}"}},
                    "5": {"class_type": "MiniMaxH3ImageToVideo", "inputs": {"clip": ["2", 0], "vae": ["3", 0], "prompt": "{{prompt}}", "width": "{{width}}", "height": "{{height}}", "length": "{{video_length}}"}},
                    "6": {"class_type": "BasicGuider", "inputs": {"model": ["1", 0], "conditioning": ["5", 0]}},
                    "7": {"class_type": "RandomNoise", "inputs": {"noise_seed": "{{seed}}"}},
                    "8": {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "res_multistep"}},
                    "9": {"class_type": "BasicScheduler", "inputs": {"model": ["1", 0], "scheduler": "simple", "steps": "{{steps}}", "denoise": 1.0}},
                    "10": {"class_type": "SamplerCustomAdvanced", "inputs": {"noise": ["7", 0], "guider": ["6", 0], "sampler": ["8", 0], "sigmas": ["9", 0], "latent_image": ["5", 1]}},
                    "11": {"class_type": "VAEDecode", "inputs": {"samples": ["10", 0], "vae": ["3", 0]}},
                    "12": {"class_type": "VAEDecodeAudio", "inputs": {"samples": ["10", 0], "vae": ["4", 0]}},
                    "13": {"class_type": "CreateVideo", "inputs": {"images": ["11", 0], "audio": ["12", 0], "fps": 24.0}},
                    "14": {"class_type": "SaveVideo", "inputs": {"video": ["13", 0], "filename_prefix": "{{prefix}}", "format": "mp4", "format.codec": "h264"}},
                },
                "macros": {
                    "conditional": [
                        {"param": "source_image", "when": "non_empty", "if_true": {"patch_nodes": {"5": {"inputs": {"first_frame": ["20", 0]}}}}, "if_false": {"remove_nodes": ["20"]}},
                        {"param": "end_image", "when": "non_empty", "if_true": {"patch_nodes": {"5": {"inputs": {"last_frame": ["21", 0]}}}}, "if_false": {"remove_nodes": ["21"]}},
                    ],
                    "lora_chain": {"param": "loras", "base_ref": ["1", 0], "node_id_start": 100},
                },
            },
        }
        g_t2v = sr.compile_comfy_graph(fl2v_recipe, {"prompt": "rainy neon street"}, seed=11, prefix="h3_t2v")
        self.assertNotIn("20", g_t2v)
        self.assertNotIn("21", g_t2v)
        self.assertEqual(g_t2v["5"]["inputs"]["length"], 124)
        self.assertEqual(g_t2v["6"]["inputs"]["model"], ["100", 0])
        self.assertEqual(g_t2v["9"]["inputs"]["model"], ["100", 0])

        g_fl = sr.compile_comfy_graph(
            fl2v_recipe,
            {"prompt": "morphing scene", "duration_sec": "8"},
            seed=12,
            prefix="h3_fl",
            remote_single_images={"source_image": "first.png", "end_image": "last.png"},
        )
        self.assertEqual(g_fl["5"]["inputs"]["first_frame"], ["20", 0])
        self.assertEqual(g_fl["5"]["inputs"]["last_frame"], ["21", 0])
        self.assertEqual(g_fl["5"]["inputs"]["length"], 192)
        self.assertEqual(g_fl["14"]["inputs"]["format.codec"], "h264")

        # Ref2VA macro wiring
        r2v_recipe = copy.deepcopy(fl2v_recipe)
        r2v_recipe["id"] = "colab_minimax_h3_r2v"
        r2v_recipe["comfy"]["graph"]["5"] = {
            "class_type": "MiniMaxH3ReferenceToVideo",
            "inputs": {"clip": ["2", 0], "vae": ["3", 0], "audio_vae": ["4", 0], "prompt": "{{prompt}}", "width": "{{width}}", "height": "{{height}}", "length": "{{video_length}}", "ref_image_size": "match"},
        }
        r2v_recipe["comfy"]["macros"] = {
            "image_list": {"param": "images", "target_node": "5", "input_prefix": "ref_images.ref_image_", "start_index": 0, "scale_mode": "none", "node_id_start": 200}
        }
        g_r2v = sr.compile_comfy_graph(r2v_recipe, {"prompt": "<Picture 1> talks to <Picture 2>"}, seed=13, prefix="r2v", remote_images=["a.png", "b.png"])
        self.assertEqual(g_r2v["5"]["inputs"]["ref_images.ref_image_0"], ["200", 0])
        self.assertEqual(g_r2v["5"]["inputs"]["ref_images.ref_image_1"], ["201", 0])

        # RelayVSR standalone x4 conditional swap
        vsr_recipe = {
            "id": "colab_relayvsr_upscale",
            "mediaType": "video",
            "defaults": {
                "relayvsr_x2_model": "relayvsr_x2_lightx2v_int8_convrot.safetensors",
                "relayvsr_x2_vae": "relayvsr_flash_vae_x2_fp32.safetensors",
                "relayvsr_x4_model": "relayvsr_x4_int8_convrot.safetensors",
                "relayvsr_x4_vae": "relayvsr_flash_vae_x4_fp32.safetensors",
            },
            "inputs": [{"key": "upscale_factor", "default": "x2"}, {"key": "max_seconds", "default": "0"}, {"key": "detail", "default": 1.0}],
            "comfy": {
                "graph": {
                    "1": {"class_type": "LoadVideo", "inputs": {"file": "{{source_video}}"}},
                    "2": {"class_type": "Video Slice", "inputs": {"video": ["1", 0], "start_time": 0.0, "duration": "{{max_seconds_float}}", "strict_duration": False}},
                    "4": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{relayvsr_x2_model}}", "weight_dtype": "default"}},
                    "5": {"class_type": "VAELoader", "inputs": {"vae_name": "{{relayvsr_x2_vae}}"}},
                    "10": {"class_type": "SaveVideo", "inputs": {"video": ["2", 0], "filename_prefix": "{{prefix}}", "format": "mp4"}},
                },
                "macros": {
                    "conditional": [{
                        "param": "upscale_factor",
                        "cases": {
                            "x2": {"patch_nodes": {"4": {"inputs": {"unet_name": "{{relayvsr_x2_model}}"}}, "5": {"inputs": {"vae_name": "{{relayvsr_x2_vae}}"}}}},
                            "x4": {"patch_nodes": {"4": {"inputs": {"unet_name": "{{relayvsr_x4_model}}"}}, "5": {"inputs": {"vae_name": "{{relayvsr_x4_vae}}"}}}},
                        },
                    }]
                },
            },
        }
        g_vsr4 = sr.compile_comfy_graph(vsr_recipe, {"upscale_factor": "x4", "max_seconds": "10"}, seed=14, prefix="vsr4", remote_single_images={"source_video": "clip.mp4"})
        self.assertEqual(g_vsr4["4"]["inputs"]["unet_name"], "relayvsr_x4_int8_convrot.safetensors")
        self.assertEqual(g_vsr4["5"]["inputs"]["vae_name"], "relayvsr_flash_vae_x4_fp32.safetensors")
        self.assertEqual(g_vsr4["2"]["inputs"]["duration"], 10.0)
        self.assertEqual(g_vsr4["10"]["inputs"]["format.codec"], "h264")

    def test_bailian_video_cmd_and_remote_heartbeat_script(self):
        bl_vid_recipe = {
            "id": "bl_video_gen",
            "name": "百炼 · 云端视频生成",
            "engine": "bailian_bl",
            "mediaType": "video",
            "inputs": [{"key": "model", "default": "auto_default"}, {"key": "ratio", "default": "9:16"}],
            "bailian": {
                "command": ["video", "generate"],
                "arg_map": {"source_image": "--image", "end_image": "--last-frame", "prompt": "--prompt", "model": "--model", "ratio": "--ratio"},
            },
        }
        cmd, meta = sr.build_bailian_cmd({
            "recipe": bl_vid_recipe,
            "params": {"prompt": "girl dancing in lantern light", "source_image": "/tmp/first.png", "end_image": "/tmp/last.png"},
            "channel": {"id": "default", "label": "API 直连", "defaultImageModel": "wan2.6-image"},
            "out_dir": "/tmp/bl_vid_out",
            "prefix": "vid_01",
            "bl_bin": "/usr/local/bin/bl",
        })
        self.assertIn("--download", cmd)
        self.assertIn("/tmp/bl_vid_out/vid_01.mp4", cmd)
        self.assertNotIn("--out-dir", cmd)
        self.assertIn("--image", cmd)
        self.assertIn("--last-frame", cmd)
        self.assertEqual(meta["mediaType"], "video")
        self.assertEqual(meta["model"], "channel_default")

        script = sr._generate_remote_prompt_script({"1": {"class_type": "SaveVideo", "inputs": {}}}, 6, max_wait_sec=2400)
        self.assertIn("PROMPT_HEARTBEAT:", script)
        self.assertIn('("videos", "gifs", "audio", "images")', script)
        self.assertIn("2400", script)

    def test_live_hub_video_asset_filenames_resolvable(self):
        hub_idx = os.path.join(sr.DEFAULT_ASSET_HUB_DIR, "catalog", "index.json")
        if not os.path.exists(hub_idx):
            self.skipTest("live comfy-asset-hub index.json not present")
        idx = sr.load_catalog_index(sr.DEFAULT_ASSET_HUB_DIR)
        expected = [
            ("wan2.1_14B_SCAIL_2_int8_convrot.safetensors", "diffusion_models"),
            ("umt5_xxl_fp8_e4m3fn_scaled.safetensors", "text_encoders"),
            ("wan_2.1_vae.safetensors", "vae"),
            ("clip_vision_h.safetensors", "clip_vision"),
            ("sam3.1_multiplex_fp16.safetensors", "checkpoints"),
            ("wan2.1_SCAIL_2_DPO_lora_bf16.safetensors", "loras"),
            ("wan2.1_SCAIL_2_relight_lora_bf16.safetensors", "loras"),
            ("lightx2v_I2V_14B_480p_cfg_step_distill_rank64_bf16.safetensors", "loras"),
            ("relayvsr_x2_lightx2v_int8_convrot.safetensors", "diffusion_models"),
            ("relayvsr_flash_vae_x2_fp32.safetensors", "vae"),
            ("relayvsr_x4_int8_convrot.safetensors", "diffusion_models"),
            ("relayvsr_flash_vae_x4_fp32.safetensors", "vae"),
            ("minimax_h3_fl2va_pruned_int8_convrot.safetensors", "diffusion_models"),
            ("minimax_h3_ref2va_pruned_int8_convrot.safetensors", "diffusion_models"),
            ("qwen3vl_32b_minimax_h3_int8_convrot.safetensors", "text_encoders"),
            ("minimax_h3_video_vae_int8_convrot.safetensors", "vae"),
            ("minimax_h3_audio_vae_fp32.safetensors", "vae"),
            ("minimax_h3_fl2v_turbo_8step_v1.0_comfyui_bf16.safetensors", "loras"),
            ("minimax_h3_fl2v_turbo_4step_v1.0_768p_comfyui_bf16.safetensors", "loras"),
            ("minimax_h3_ref2v_turbo_4step_v0.1_comfyui_bf16.safetensors", "loras"),
            # Curated Inbox + PRISM/TriPRISM/DaSiWa/SolVAE/Upscaler/w4a8/GH assets
            ("Minimax-h3_Singularity_x_10Eros-Max_PRISM_int8.safetensors", "diffusion_models"),
            ("Sulphur3_10ErosMax_SingularityV2_TriPRISM_dmad_pdmd_realism_int8_convrot.safetensors", "diffusion_models"),
            ("dasiwa_minimax_h3_ref2va_v5xs_pruned_graviton_turbo_int8_row-wise_convrot_runtime_mixed.safetensors", "diffusion_models"),
            ("minimax_h3_image_pruned_w4a8.safetensors", "diffusion_models"),
            ("minimax_h3_sol_vae_int8_convrot.safetensors", "vae"),
            ("minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors", "latent_upscale_models"),
            ("minimax_h3_taomate_3step_lora_avg_rank_19_bf16.safetensors", "loras"),
            ("minimax-H3-image-高清放大_GH.safetensors", "loras"),
        ]
        for fn, fallback in expected:
            res = sr.resolve_asset_source(idx, fn, fallback_subdir=fallback)
            self.assertIsNotNone(res, f"missing video asset {fn} in live hub index.json")
            self.assertEqual(res["subdir"], fallback)
            self.assertTrue(res["preferred_source"], f"no source tier for {fn}")

    def test_minimax_h3_video_two_pass_3d_latent_upscale(self):
        recipe = {
            "id": "colab_minimax_h3_video",
            "mediaType": "video",
            "defaults": {
                "diffusion_model": "Minimax-h3_Singularity_x_10Eros-Max_PRISM_int8.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
                "vae": "minimax_h3_sol_vae_int8_convrot.safetensors",
                "audio_vae": "minimax_h3_audio_vae_fp32.safetensors",
                "latent_upscaler": "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors",
            },
            "inputs": [
                {"key": "ratio", "default": "16:9", "options": [{"value": "16:9", "width": 1344, "height": 768}]},
                {"key": "duration_sec", "default": "5"},
                {"key": "steps", "default": 4},
                {"key": "loras", "default": [{"name": "minimax_h3_fl2v_turbo_4step_v1.3_768p_comfyui_bf16.safetensors", "strength": 1.0}]},
            ],
            "comfy": {
                "graph": {
                    "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
                    "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "{{text_encoder}}", "type": "minimax", "device": "default"}},
                    "3": {"class_type": "VAELoader", "inputs": {"vae_name": "{{vae}}"}},
                    "4": {"class_type": "VAELoader", "inputs": {"vae_name": "{{audio_vae}}"}},
                    "5": {"class_type": "MiniMaxH3ImageToVideo", "inputs": {"clip": ["2", 0], "vae": ["3", 0], "prompt": "{{prompt}}", "width": "{{width}}", "height": "{{height}}", "length": "{{video_length}}"}},
                    "6": {"class_type": "BasicGuider", "inputs": {"model": ["1", 0], "conditioning": ["5", 0]}},
                    "7": {"class_type": "RandomNoise", "inputs": {"noise_seed": "{{seed}}"}},
                    "8": {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "res_multistep"}},
                    "9": {"class_type": "BasicScheduler", "inputs": {"model": ["1", 0], "scheduler": "simple", "steps": "{{steps}}", "denoise": 1.0}},
                    "10": {"class_type": "SamplerCustomAdvanced", "inputs": {"noise": ["7", 0], "guider": ["6", 0], "sampler": ["8", 0], "sigmas": ["9", 0], "latent_image": ["5", 1]}},
                    "11": {"class_type": "VAEDecode", "inputs": {"samples": ["10", 0], "vae": ["3", 0]}},
                    "12": {"class_type": "VAEDecodeAudio", "inputs": {"samples": ["10", 0], "vae": ["4", 0]}},
                    "13": {"class_type": "CreateVideo", "inputs": {"images": ["11", 0], "audio": ["12", 0], "fps": 24.0}},
                    "14": {"class_type": "SaveVideo", "inputs": {"video": ["13", 0], "filename_prefix": "{{prefix}}", "format": "mp4", "format.codec": "h264"}},
                },
                "macros": {"lora_chain": {"param": "loras", "base_ref": ["1", 0], "node_id_start": 100}},
            },
        }
        g = sr.compile_comfy_graph(
            recipe,
            {
                "prompt": "sunlit dancer in courtyard",
                "two_pass_upscale": True,
                "upscale_scale": "1.5",
                "pass2_steps": 4,
                "pass2_denoise": 0.5,
            },
            seed=77,
            prefix="h3_2pass",
        )
        self.assertEqual(g["30"]["class_type"], "LatentUpscaleModelLoader")
        self.assertEqual(g["30"]["inputs"]["model_name"], "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors")
        self.assertEqual(g["31"]["class_type"], "MiniMaxH3LatentUpscaleWithModel")
        self.assertEqual(g["31"]["inputs"]["samples"], ["10", 0])
        self.assertEqual(g["31"]["inputs"]["width"], 2016)
        self.assertEqual(g["31"]["inputs"]["height"], 1152)
        self.assertEqual(g["33"]["class_type"], "BasicScheduler")
        self.assertEqual(g["33"]["inputs"]["model"], ["100", 0])
        self.assertEqual(g["33"]["inputs"]["steps"], 4)
        self.assertAlmostEqual(g["33"]["inputs"]["denoise"], 0.5)
        self.assertEqual(g["34"]["class_type"], "SamplerCustomAdvanced")
        self.assertEqual(g["11"]["inputs"]["samples"], ["34", 0])
        self.assertEqual(g["12"]["inputs"]["samples"], ["34", 0])
        req = sr.extract_required_assets(g)
        self.assertIn({"filename": "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors", "subdir": "latent_upscale_models"}, req)

    def test_minimax_h3_tiled_upscale_single_and_multi_tile(self):
        recipe = {
            "id": "colab_minimax_h3_upscale",
            "mediaType": "image",
            "defaults": {
                "diffusion_model": "minimax_h3_image_pruned_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors",
                "vae": "minimax_h3_image_vae_fp16.safetensors",
                "upscale_lora": "minimax-H3-image-高清放大_GH.safetensors",
            },
            "inputs": [
                {"key": "output_long_edge", "default": "4096"},
                {"key": "tile_size", "default": "2048"},
                {"key": "color_match", "default": "wavelet"},
                {"key": "steps", "default": 6},
                {"key": "sampler_name", "default": "lcm"},
            ],
            "comfy": {"builder": "minimax_h3_tiled_upscale"},
        }
        # 1. Single-tile 2K restore
        g1 = sr.compile_comfy_graph(
            recipe,
            {"output_long_edge": "2048", "tile_size": "2048", "color_match": "wavelet", "steps": 6},
            seed=11,
            prefix="h3up1",
            remote_single_images={"source_image": "src.png"},
            media_meta={"source_image": {"width": 1024, "height": 768}},
        )
        self.assertEqual(g1["100"]["class_type"], "LoraLoaderModelOnly")
        self.assertEqual(g1["100"]["inputs"]["lora_name"], "minimax-H3-image-高清放大_GH.safetensors")
        self.assertEqual(g1["5"]["inputs"]["resize_type.width"], 2048)
        self.assertEqual(g1["5"]["inputs"]["resize_type.height"], 1536)
        self.assertFalse(any(n.get("class_type") == "ImageCrop" for n in g1.values()))
        self.assertEqual(len([n for n in g1.values() if n.get("class_type") == "MiniMaxH3ImageConditioning"]), 1)
        self.assertTrue(any(n.get("class_type") == "ColorTransfer" and n["inputs"]["method"] == "wavelet" for n in g1.values()))
        self.assertEqual(g1["490"]["class_type"], "SaveImage")

        # 2. Multi-tile 4K tiled restore
        g4 = sr.compile_comfy_graph(
            recipe,
            {"output_long_edge": "4096", "tile_size": "2048", "color_match": "wavelet", "steps": 6},
            seed=22,
            prefix="h3up4",
            remote_single_images={"source_image": "src.png"},
            media_meta={"source_image": {"width": 1024, "height": 1024}},
        )
        self.assertEqual(g4["5"]["inputs"]["resize_type.width"], 4096)
        self.assertEqual(g4["5"]["inputs"]["resize_type.height"], 4096)
        crops = [n for n in g4.values() if n.get("class_type") == "ImageCrop"]
        comps = [n for n in g4.values() if n.get("class_type") == "ImageCompositeMasked"]
        feathers = [n for n in g4.values() if n.get("class_type") == "FeatherMask"]
        self.assertEqual(len(crops), 9)
        self.assertEqual(len(comps), 9)
        self.assertGreaterEqual(len(feathers), 8)
        self.assertEqual(g4["490"]["class_type"], "SaveImage")

    def test_select_colab_runtime_routing_and_fallbacks(self):
        h3_recipe = {
            "id": "colab_minimax_h3",
            "defaults": {
                "diffusion_model": "minimax_h3_image_pruned_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
                "vae": "minimax_h3_image_vae_fp16.safetensors",
            },
        }
        r2v_recipe = {
            "id": "colab_minimax_h3_r2v",
            "defaults": {
                "diffusion_model": "minimax_h3_ref2va_pruned_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
                "vae": "minimax_h3_video_vae_int8_convrot.safetensors",
            },
        }
        ideo_recipe = {
            "id": "colab_ideogram46",
            "defaults": {
                "diffusion_model": "ideogram_4.6_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_8b_int8_convrot.safetensors",
                "vae": "flux2-vae.safetensors",
            },
        }
        seed_recipe = {"id": "colab_seedvr2_upscale", "defaults": {}}
        relay_recipe = {"id": "colab_relayvsr_upscale", "defaults": {}}

        self.assertEqual(sr.select_colab_runtime(h3_recipe, {"runtime_backend": "auto"}, "L4")[0], "tela")
        self.assertEqual(sr.select_colab_runtime(h3_recipe, {"runtime_backend": "auto"}, "G4")[0], "tela")

        for gpu in ("A100", "H100", "T4"):
            be, note = sr.select_colab_runtime(h3_recipe, {"runtime_backend": "auto"}, gpu)
            self.assertEqual(be, "comfyui")
            self.assertIn(gpu, note)

        with self.assertRaises(ValueError):
            sr.select_colab_runtime(h3_recipe, {"runtime_backend": "tela"}, "A100")

        # Auto fallbacks for incompatible models / modes
        be_da, note_da = sr.select_colab_runtime(
            r2v_recipe,
            {"runtime_backend": "auto", "diffusion_model": "dasiwa_minimax_h3_ref2va_v5xs.safetensors"},
            "L4",
        )
        self.assertEqual(be_da, "comfyui")
        self.assertIn("DaSiWa", note_da)

        self.assertEqual(
            sr.select_colab_runtime(
                h3_recipe,
                {"runtime_backend": "auto", "text_encoder": "qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors"},
                "L4",
            )[0],
            "comfyui",
        )
        self.assertEqual(
            sr.select_colab_runtime(
                h3_recipe,
                {"runtime_backend": "auto", "text_encoder": "qwen3vl_32b_minimax_h3_nvfp4_awq.safetensors"},
                "G4",
            )[0],
            "tela",
        )
        self.assertEqual(
            sr.select_colab_runtime(
                r2v_recipe,
                {"runtime_backend": "auto", "vae": "minimax_h3_sol_vae_int8_convrot.safetensors"},
                "L4",
            )[0],
            "comfyui",
        )
        self.assertEqual(
            sr.select_colab_runtime(
                seed_recipe,
                {"runtime_backend": "auto", "upscale_engine": "esrgan"},
                "L4",
            )[0],
            "comfyui",
        )
        self.assertEqual(
            sr.select_colab_runtime(
                relay_recipe,
                {"runtime_backend": "auto", "max_seconds": "5"},
                "L4",
            )[0],
            "comfyui",
        )
        self.assertEqual(
            sr.select_colab_runtime(
                ideo_recipe,
                {"runtime_backend": "auto", "loras": [{"name": "style.safetensors", "strength": 1.0, "strength_clip": 0.5}]},
                "L4",
            )[0],
            "comfyui",
        )

        be_id, note_id = sr.select_colab_runtime(ideo_recipe, {"runtime_backend": "auto", "use_magic_prompt": True}, "L4")
        self.assertEqual(be_id, "tela")
        self.assertIn("MagicPrompt", note_id)

    def test_extract_tela_required_assets_and_compile_commands(self):
        # 1. Ideogram 4.6 single-ref snapback + extract_tela_required_assets skips MagicPrompt LoRA
        ideo_sample_graph = {
            "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "ideogram_4.6_int8_convrot.safetensors"}},
            "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "qwen3vl_8b_int8_convrot.safetensors"}},
            "3": {"class_type": "VAELoader", "inputs": {"vae_name": "flux2-vae.safetensors"}},
            "4": {"class_type": "LoraLoader", "inputs": {"lora_name": "qwen3vl_8b_ideogram_4.6_magic_prompt_lora_bf16.safetensors"}},
        }
        ideo_assets = sr.extract_tela_required_assets({"id": "colab_ideogram46"}, {}, ideo_sample_graph)
        self.assertFalse(any(a["filename"] == "qwen3vl_8b_ideogram_4.6_magic_prompt_lora_bf16.safetensors" for a in ideo_assets))
        self.assertEqual(len(ideo_assets), 3)

        ideo_recipe = {
            "id": "colab_ideogram46",
            "defaults": {
                "diffusion_model": "ideogram_4.6_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_8b_int8_convrot.safetensors",
                "vae": "flux2-vae.safetensors",
            },
            "inputs": [{"key": "ratio", "default": "3:4", "options": [{"value": "3:4", "width": 896, "height": 1152}]}],
        }
        cmd_snap = sr.compile_tela_command(
            ideo_recipe,
            {"prompt": "replace blue jacket", "use_snapback": True, "steps": 12},
            seed=42,
            out_path="/content/studio_output/out.png",
            remote_image_names=["ref1.png"],
            gpu_type="L4",
        )
        self.assertIn("--snapback", cmd_snap)
        self.assertNotIn("--size", cmd_snap)
        self.assertIn("--vram-budget", cmd_snap)

        cmd_multi = sr.compile_tela_command(
            ideo_recipe,
            {"prompt": "blend outfits", "use_snapback": True, "ratio": "3:4", "steps": 12},
            seed=42,
            out_path="/content/studio_output/out.png",
            remote_image_names=["ref1.png", "ref2.png"],
            gpu_type="G4",
        )
        self.assertEqual(cmd_multi[cmd_multi.index("--snapback") + 1], "off")
        self.assertEqual(cmd_multi[cmd_multi.index("--size") + 1], "896x1152")
        self.assertNotIn("--vram-budget", cmd_multi)

        # 2. MiniMax H3 Image: INT8 fold vs W4A8 branch, no --steps
        h3_recipe = {
            "id": "colab_minimax_h3",
            "defaults": {
                "diffusion_model": "minimax_h3_image_pruned_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
                "vae": "minimax_h3_image_vae_fp16.safetensors",
            },
            "inputs": [{"key": "ratio", "default": "1:1", "options": [{"value": "1:1", "width": 1024, "height": 1024}]}],
        }
        cmd_h3_fold = sr.compile_tela_command(
            h3_recipe,
            {"prompt": "neon portrait", "loras": [{"name": "minimax-H3-image-高清放大_GH.safetensors", "strength": 0.9}]},
            seed=99,
            out_path="/content/studio_output/h3.png",
            gpu_type="L4",
        )
        self.assertNotIn("--steps", cmd_h3_fold)
        self.assertIn("minimax-H3-image-高清放大_GH.safetensors:0.9:fold", cmd_h3_fold)
        self.assertIn("--vram-budget", cmd_h3_fold)

        cmd_h3_branch = sr.compile_tela_command(
            h3_recipe,
            {"prompt": "neon portrait", "diffusion_model": "minimax_h3_image_pruned_w4a8.safetensors"},
            seed=100,
            out_path="/content/studio_output/h3b.png",
            gpu_type="G4",
        )
        self.assertEqual(cmd_h3_branch[cmd_h3_branch.index("--lora") + 1], "none")
        self.assertIn("dit=w4a8", cmd_h3_branch)
        self.assertNotIn("--vram-budget", cmd_h3_branch)

        # 3. MiniMax H3 Video: Spark + Spectral vs Two-Pass suppressing Spectral
        vid_recipe = {
            "id": "colab_minimax_h3_video",
            "defaults": {
                "diffusion_model": "minimax_h3_fl2va_pruned_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
                "vae": "minimax_h3_video_vae_int8_convrot.safetensors",
                "latent_upscaler": "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors",
            },
            "inputs": [{"key": "ratio", "default": "16:9", "options": [{"value": "16:9", "width": 864, "height": 480}]}],
        }
        cmd_vid_spec = sr.compile_tela_command(
            vid_recipe,
            {"prompt": "ocean wave", "steps": 8, "duration_sec": "5", "tela_spark": True, "tela_spectral": True, "two_pass_upscale": False},
            seed=7,
            out_path="/content/studio_output/v1.mp4",
            remote_single_images={"source_image": "f0.png", "end_image": "f1.png"},
            gpu_type="L4",
        )
        self.assertIn("--first-frame", cmd_vid_spec)
        self.assertIn("--last-frame", cmd_vid_spec)
        self.assertIn("--spark", cmd_vid_spec)
        self.assertIn("--spectral", cmd_vid_spec)

        cmd_vid_2p = sr.compile_tela_command(
            vid_recipe,
            {"prompt": "ocean wave", "steps": 8, "pass2_steps": 3, "upscale_scale": "1.5", "tela_spectral": True, "two_pass_upscale": True},
            seed=8,
            out_path="/content/studio_output/v2.mp4",
            gpu_type="L4",
        )
        self.assertNotIn("--spectral", cmd_vid_2p)
        lu_spec = cmd_vid_2p[cmd_vid_2p.index("--latent-upscaler") + 1]
        self.assertEqual(lu_spec, "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors:5+3:x1.5")

        # 4. MiniMax H3 R2V
        r2v_recipe = {
            "id": "colab_minimax_h3_r2v",
            "defaults": {
                "diffusion_model": "minimax_h3_ref2va_pruned_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
                "vae": "minimax_h3_video_vae_int8_convrot.safetensors",
            },
            "inputs": [{"key": "ratio", "default": "16:9", "options": [{"value": "16:9", "width": 864, "height": 480}]}],
        }
        cmd_r2v = sr.compile_tela_command(
            r2v_recipe,
            {"prompt": "<Picture 1> walking", "ref_image_size": "max", "steps": 4},
            seed=9,
            out_path="/content/studio_output/r2v.mp4",
            remote_image_names=["c1.png", "c2.png"],
            gpu_type="L4",
        )
        self.assertIn("/content/studio_input/c1.png:max", cmd_r2v)
        self.assertIn("/content/studio_input/c2.png:max", cmd_r2v)

        # 5. SeedVR2 & RelayVSR
        cmd_seed = sr.compile_tela_command(
            {"id": "colab_seedvr2_upscale", "defaults": {"seedvr2_vae": "seedvr2_ema_vae_fp16.safetensors"}},
            {"seedvr2_model": "seedvr2_7b_int8_convrot.safetensors", "scale": 1.5},
            seed=12,
            out_path="/content/studio_output/up.png",
            remote_single_images={"source_image": "src.png"},
            gpu_type="L4",
        )
        self.assertIn(
            "/content/studio_models/diffusion_models/seedvr2_7b_int8_convrot.safetensors:x1.5:vae=/content/studio_models/vae/seedvr2_ema_vae_fp16.safetensors:color-fix=adain:seed=12",
            cmd_seed,
        )

        cmd_relay = sr.compile_tela_command(
            {
                "id": "colab_relayvsr_upscale",
                "defaults": {
                    "relayvsr_x4_model": "relayvsr_x4_int8_convrot.safetensors",
                    "relayvsr_x4_vae": "relayvsr_flash_vae_x4_fp32.safetensors",
                },
            },
            {"upscale_factor": "x4", "detail": 0.8},
            seed=15,
            out_path="/content/studio_output/rv.mp4",
            remote_single_images={"source_video": "vid.mp4"},
            gpu_type="L4",
        )
        self.assertIn(
            "/content/studio_models/diffusion_models/relayvsr_x4_int8_convrot.safetensors:x4:vae=/content/studio_models/vae/relayvsr_flash_vae_x4_fp32.safetensors:detail=0.8:seed=15",
            cmd_relay,
        )

    def test_generated_remote_tela_scripts_valid_python(self):
        import ast
        boot_src = sr._generate_remote_tela_bootstrap_script(
            tier1_assets=[{"filename": "m.safetensors", "subdir": "diffusion_models", "url": "https://example.com/m", "size_bytes": 123, "requires_hf_token": False}],
            tier3_assets=[],
            has_gdrive_manifest=False,
            has_hf_token=False,
            min_free_gb=30.0,
            allow_fallback=True,
        )
        ast.parse(boot_src)
        self.assertIn("/content/studio_models", boot_src)
        self.assertIn("kernel_image_ok", boot_src)
        self.assertIn("ffprobe", boot_src)
        self.assertIn("try_crosslink", boot_src)

        comfy_boot_src = sr._generate_remote_bootstrap_script(
            custom_nodes=[],
            tier1_assets=[],
            tier3_assets=[],
            has_gdrive_manifest=False,
            has_hf_token=False,
            unload_before=False,
            min_free_gb=30.0,
        )
        ast.parse(comfy_boot_src)
        self.assertIn("try_crosslink", comfy_boot_src)

        render_src = sr._generate_remote_tela_render_script(
            ["~/.local/bin/tela", "render", "-o", "/content/studio_output/a.png"],
            out_path="/content/studio_output/a.png",
            max_wait_sec=300,
        )
        ast.parse(render_src)
        self.assertIn("OUTPUT_FILE:", render_src)

    def test_viggle_remake_tela_and_comfy_graphs(self):
        import ast

        viggle_recipe = {
            "id": "colab_viggle_remake",
            "family": "viggle_remake",
            "defaults": {
                "diffusion_model": "viggle-remake-swap-int4.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
                "vae": "minimax_h3_video_vae_int8_convrot.safetensors",
                "audio_vae": "minimax_h3_audio_vae_fp32.safetensors",
                "comfy_swap_model": "viggle_remake_swap_pruned_int8_convrot.safetensors",
                "comfy_edit_model": "viggle_remake_edit_pruned_int8_convrot.safetensors",
                "swap_lora": "viggle_remake_swap_comfyui.safetensors",
                "edit_lora": "viggle_remake_edit_comfyui.safetensors",
            },
            "comfy": {
                "builder": "viggle_remake",
                "custom_nodes": ["hf_dir:Viggle/Viggle-Remake/comfyui/ComfyUI-Viggle-Remake"],
            },
        }

        # 1. Tela swap vs edit commands
        cmd_swap = sr.compile_tela_command(
            viggle_recipe,
            {
                "mode": "swap",
                "prompt": "<Video 1> replace man with <Picture 1>",
                "pins": "12, 184",
                "frames": "226",
                "short_edge": "736",
                "keyframe_until": 0.9,
            },
            seed=42,
            out_path="/content/studio_output/vw.mp4",
            remote_image_names=["ref1.png", "ref2.png"],
            remote_single_images={"source_video": "src.mp4"},
            gpu_type="L4",
        )
        self.assertIn("--preset", cmd_swap)
        self.assertEqual(cmd_swap[cmd_swap.index("--preset") + 1], "viggle-remake")
        self.assertEqual(cmd_swap[cmd_swap.index("--checkpoint") + 1], "viggle-remake-swap-int4.safetensors")
        self.assertEqual(cmd_swap[cmd_swap.index("--pins") + 1], "12,184")
        self.assertEqual(cmd_swap[cmd_swap.index("--frames") + 1], "226")
        self.assertEqual(cmd_swap[cmd_swap.index("--size") + 1], "1280x736")
        self.assertNotIn("--spectral", cmd_swap)
        ref_vals = [cmd_swap[i + 1] for i, tok in enumerate(cmd_swap) if tok == "--ref"]
        self.assertEqual(ref_vals[0], "/content/studio_input/src.mp4")
        self.assertEqual(ref_vals[1:], ["/content/studio_input/ref1.png", "/content/studio_input/ref2.png"])

        cmd_edit = sr.compile_tela_command(
            viggle_recipe,
            {"mode": "edit", "prompt": "remove turbines", "frames": "120"},
            seed=7,
            out_path="/content/studio_output/ve.mp4",
            remote_image_names=["ref1.png"],
            remote_single_images={"source_video": "src.mp4"},
            gpu_type="L4",
        )
        self.assertEqual(cmd_edit[cmd_edit.index("--checkpoint") + 1], "viggle-remake-edit-int4.safetensors")
        self.assertIn("--knots", cmd_edit)
        self.assertEqual(cmd_edit[cmd_edit.index("--frames") + 1], "124")

        # 2. Tela assets only request standalone weights (4 files)
        req_t = sr.extract_tela_required_assets(viggle_recipe, {"mode": "edit"}, {})
        fns_t = [a["filename"] for a in req_t]
        self.assertIn("viggle-remake-edit-int4.safetensors", fns_t)
        self.assertNotIn("viggle_remake_edit_comfyui.safetensors", fns_t)

        # 3. Runtime selection L4 NVFP4 auto fallback vs G4 Tela
        rt_l4, _ = sr.select_colab_runtime(viggle_recipe, {"diffusion_model": "viggle-remake-swap-nvfp4.safetensors"}, "L4")
        self.assertEqual(rt_l4, "comfyui")
        rt_g4, _ = sr.select_colab_runtime(viggle_recipe, {"diffusion_model": "viggle-remake-swap-nvfp4.safetensors"}, "G4")
        self.assertEqual(rt_g4, "tela")

        # 4. ComfyUI graph: INT4 switches to comfy swap int8 (no LoraLoaderBypassModelOnly); FL2VA adds bypass LoRA
        g_int8 = sr.compile_comfy_graph(
            viggle_recipe,
            {"mode": "swap", "prompt": "remake", "diffusion_model": "viggle-remake-swap-int4.safetensors"},
            seed=5,
            prefix="vr",
            remote_images=["r1.png"],
            remote_single_images={"source_video": "src.mp4"},
            media_meta={"source_video": {"has_audio": False}},
        )
        self.assertEqual(g_int8["1"]["inputs"]["unet_name"], "viggle_remake_swap_pruned_int8_convrot.safetensors")
        self.assertNotIn("2", g_int8)
        self.assertEqual(g_int8["3"]["inputs"]["model"], ["1", 0])
        self.assertNotIn("audio", g_int8["11"]["inputs"])

        g_fl2va = sr.compile_comfy_graph(
            viggle_recipe,
            {"mode": "edit", "prompt": "edit", "diffusion_model": "minimax_h3_fl2va_pruned_int8_convrot.safetensors"},
            seed=6,
            prefix="vr2",
            remote_images=["r1.png", "r2.png"],
            remote_single_images={"source_video": "src.mp4"},
        )
        self.assertEqual(g_fl2va["2"]["class_type"], "LoraLoaderBypassModelOnly")
        self.assertEqual(g_fl2va["2"]["inputs"]["lora_name"], "viggle_remake_edit_comfyui.safetensors")
        self.assertEqual(g_fl2va["3"]["inputs"]["model"], ["2", 0])
        self.assertIn("0.983607", g_fl2va["15"]["inputs"]["sigmas"])

        # 5. Bootstrap hf_dir script parses cleanly
        boot_cn = sr._generate_remote_bootstrap_script(
            custom_nodes=["hf_dir:Viggle/Viggle-Remake/comfyui/ComfyUI-Viggle-Remake"],
            tier1_assets=[],
            tier3_assets=[],
            has_gdrive_manifest=False,
            has_hf_token=False,
            unload_before=False,
            min_free_gb=25.0,
        )
        ast.parse(boot_cn)
        self.assertIn('startswith("hf_dir:")', boot_cn)

    def test_h3_extend_window_audio_and_dub(self):
        vid_recipe = {
            "id": "colab_minimax_h3_video",
            "defaults": {
                "diffusion_model": "minimax_h3_fl2va_pruned_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
                "vae": "minimax_h3_video_vae_int8_convrot.safetensors",
                "audio_vae": "minimax_h3_audio_vae_fp32.safetensors",
                "latent_upscaler": "minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors",
            },
            "inputs": [{"key": "ratio", "default": "16:9", "options": [{"value": "16:9", "width": 864, "height": 480}]}],
            "comfy": {
                "graph": {
                    "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{diffusion_model}}"}},
                    "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "{{text_encoder}}", "type": "minimax"}},
                    "3": {"class_type": "VAELoader", "inputs": {"vae_name": "{{vae}}"}},
                    "4": {"class_type": "VAELoader", "inputs": {"vae_name": "{{audio_vae}}"}},
                    "5": {"class_type": "MiniMaxH3ImageToVideo", "inputs": {"clip": ["2", 0], "vae": ["3", 0], "prompt": "{{prompt}}", "width": "{{width}}", "height": "{{height}}", "length": "{{video_length}}"}},
                    "6": {"class_type": "BasicGuider", "inputs": {"model": ["1", 0], "conditioning": ["5", 0]}},
                    "8": {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "res_multistep"}},
                    "10": {"class_type": "SamplerCustomAdvanced", "inputs": {}},
                    "11": {"class_type": "VAEDecode", "inputs": {"samples": ["10", 0], "vae": ["3", 0]}},
                    "12": {"class_type": "VAEDecodeAudio", "inputs": {"samples": ["10", 0], "vae": ["4", 0]}},
                }
            },
        }
        # 15s + extend + two_pass + clone audio -> window-frames 124, --extend :soft, no --spectral, no split --latent-upscaler
        cmd_ext = sr.compile_tela_command(
            vid_recipe,
            {
                "prompt": "Beat 0 || Beat 1",
                "duration_sec": "15",
                "extend_overlap_frames": "39",
                "two_pass_upscale": True,
                "tela_spectral": True,
                "audio_mode": "clone",
            },
            seed=11,
            out_path="/content/studio_output/ext.mp4",
            remote_single_images={"extend_video": "prev.mp4", "reference_audio": "voice.wav"},
            gpu_type="L4",
        )
        self.assertEqual(cmd_ext[cmd_ext.index("--extend") + 1], "/content/studio_input/prev.mp4:39:soft")
        self.assertEqual(cmd_ext[cmd_ext.index("--window-frames") + 1], "124")
        self.assertEqual(cmd_ext[cmd_ext.index("--window-blend") + 1], "warmup:4:5")
        self.assertIn("/content/studio_input/voice.wav", cmd_ext)
        self.assertEqual(cmd_ext[cmd_ext.index("--audio") + 1], "generate")
        self.assertNotIn("--spectral", cmd_ext)
        self.assertNotIn("--latent-upscaler", cmd_ext)
        self.assertEqual(cmd_ext[cmd_ext.index("--frames") + 1], "362")

        # Forced audio mode
        cmd_forced = sr.compile_tela_command(
            vid_recipe,
            {"prompt": "talking", "duration_sec": "5", "audio_mode": "forced"},
            seed=12,
            out_path="/content/studio_output/f.mp4",
            remote_single_images={"reference_audio": "song.mp3"},
            gpu_type="L4",
        )
        self.assertEqual(cmd_forced[cmd_forced.index("--audio") + 1], "/content/studio_input/song.mp3")

        # ComfyUI extend_video + forced audio injects MiniMaxH3AddGuide + Video Slice
        g_ext = sr.compile_comfy_graph(
            vid_recipe,
            {"prompt": "continue", "extend_overlap_frames": "22", "audio_mode": "forced"},
            seed=13,
            prefix="extc",
            remote_single_images={"extend_video": "prev.mp4", "reference_audio": "voice.wav"},
            media_meta={"extend_video": {"duration_sec": 5.0, "has_audio": True}},
        )
        self.assertEqual(g_ext["40"]["class_type"], "LoadAudio")
        self.assertEqual(g_ext["45"]["class_type"], "LoadVideo")
        self.assertEqual(g_ext["46"]["class_type"], "Video Slice")
        self.assertEqual(g_ext["48"]["class_type"], "MiniMaxH3AddGuide")
        self.assertEqual(g_ext["6"]["inputs"]["conditioning"], ["48", 0])

        # MiniMax H3 Dub Tela + ComfyUI
        dub_recipe = {
            "id": "colab_minimax_h3_dub",
            "defaults": {
                "diffusion_model": "minimax_h3_ref2va_pruned_int8_convrot.safetensors",
                "text_encoder": "qwen3vl_32b_minimax_h3_int8_convrot.safetensors",
                "vae": "minimax_h3_video_vae_int8_convrot.safetensors",
                "audio_vae": "minimax_h3_audio_vae_fp32.safetensors",
            },
            "comfy": {"builder": "minimax_h3_dub"},
        }
        cmd_dub = sr.compile_tela_command(
            dub_recipe,
            {"prompt": "steady rain and footsteps", "output_format": "wav", "steps": 6},
            seed=19,
            out_path="/content/studio_output/dub.wav",
            remote_single_images={"source_video": "silent.mp4", "reference_audio": "spk.wav"},
            gpu_type="L4",
        )
        self.assertEqual(cmd_dub[cmd_dub.index("--dub") + 1], "/content/studio_input/silent.mp4")
        self.assertEqual(cmd_dub[cmd_dub.index("--ref") + 1], "/content/studio_input/spk.wav")
        self.assertEqual(cmd_dub[-1], "/content/studio_output/dub.wav")

        g_dub_wav = sr.compile_comfy_graph(
            dub_recipe,
            {"prompt": "dub audio", "output_format": "wav"},
            seed=20,
            prefix="dubw",
            remote_single_images={"source_video": "silent.mp4"},
            media_meta={"source_video": {"width": 1280, "height": 720, "duration_sec": 4.0}},
        )
        self.assertEqual(g_dub_wav["13"]["class_type"], "SaveAudioAdvanced")
        self.assertEqual(g_dub_wav["13"]["inputs"]["format"], "flac")

    def test_minimax_music3_comfy_graph_and_audio_prompt_extract(self):
        music_recipe = {
            "id": "colab_minimax_music3",
            "defaults": {
                "diffusion_model": "minimax_music3_dit_int8_convrot.safetensors",
                "text_encoder": "minimax_music3_text_encoder_pruned_int8_convrot.safetensors",
                "vae": "minimax_music3_dav.safetensors",
            },
            "comfy": {
                "graph": {
                    "1": {"class_type": "UNETLoader", "inputs": {"unet_name": "{{diffusion_model}}", "weight_dtype": "default"}},
                    "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": "{{text_encoder}}", "type": "minimax", "device": "default"}},
                    "3": {"class_type": "VAELoader", "inputs": {"vae_name": "{{vae}}"}},
                    "4": {"class_type": "MiniMaxMusic3TextEncode", "inputs": {"clip": ["2", 0], "caption": "{{prompt}}", "lyrics": "{{lyrics}}", "seed": "{{seed}}", "max_duration": "{{max_duration_float}}", "cfg_scale": "{{cfg_float}}", "top_k": "{{top_k_int}}"}},
                    "5": {"class_type": "ConditioningZeroOut", "inputs": {"conditioning": ["4", 0]}},
                    "6": {"class_type": "EmptyMiniMaxMusic3LatentAudio", "inputs": {"seconds": ["4", 1], "batch_size": 1}},
                    "7": {"class_type": "KSampler", "inputs": {"model": ["1", 0], "seed": "{{seed}}", "steps": "{{steps}}", "cfg": "{{cfg_float}}", "sampler_name": "euler", "scheduler": "simple", "positive": ["4", 0], "negative": ["5", 0], "latent_image": ["6", 0], "denoise": 1.0}},
                    "8": {"class_type": "VAEDecodeAudioTiled", "inputs": {"samples": ["7", 0], "vae": ["3", 0], "tile_size": 1536, "overlap": 64}},
                    "9": {"class_type": "SaveAudioAdvanced", "inputs": {"audio": ["8", 0], "filename_prefix": "{{prefix}}", "format": "{{audio_format}}"}},
                }
            },
        }
        g_mp3 = sr.compile_comfy_graph(
            music_recipe,
            {"prompt": "City Pop", "lyrics": "[Verse]\nHello", "max_duration": 90, "audio_format": "mp3", "cfg": 1.7, "top_k": 50, "tiled_decode": True},
            seed=101,
            prefix="m3",
        )
        self.assertEqual(g_mp3["8"]["class_type"], "VAEDecodeAudioTiled")
        self.assertEqual(g_mp3["9"]["inputs"]["format"], "mp3")
        self.assertEqual(g_mp3["9"]["inputs"]["format.quality"], "V0")
        self.assertEqual(g_mp3["4"]["inputs"]["max_duration"], 90.0)

        g_flac = sr.compile_comfy_graph(
            music_recipe,
            {"prompt": "Ambient", "lyrics": "[Instrumental]", "audio_format": "flac", "tiled_decode": False},
            seed=102,
            prefix="m3f",
        )
        self.assertEqual(g_flac["8"]["class_type"], "VAEDecodeAudio")
        self.assertEqual(g_flac["9"]["inputs"]["format"], "flac")
        self.assertNotIn("format.quality", g_flac["9"]["inputs"])

        prompt_js = sr._generate_remote_prompt_script(g_mp3, total_steps=30, max_wait_sec=300)
        self.assertIn('("videos", "gifs", "audio", "images")', prompt_js)

    def test_local_ffmpeg_trim_split_scene_and_merge(self):
        import shutil
        if not (shutil.which("ffmpeg") or os.path.exists("/usr/local/bin/ffmpeg")):
            self.skipTest("ffmpeg not installed")
        ffmpeg_bin = shutil.which("ffmpeg") or "/usr/local/bin/ffmpeg"
        with tempfile.TemporaryDirectory() as tmpd:
            clip_a = os.path.join(tmpd, "clip_a.mp4")
            clip_b = os.path.join(tmpd, "clip_b_scene.mp4")
            # Clip A: 2.5s solid blue with 440Hz sine audio
            subprocess.run(
                [
                    ffmpeg_bin, "-y", "-v", "error",
                    "-f", "lavfi", "-i", "color=c=blue:s=320x240:r=24:d=2.5",
                    "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=2.5",
                    "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", clip_a,
                ],
                check=True, timeout=30,
            )
            # Clip B: 2.4s silent clip with sharp red -> bright green cut at 1.2s for scene detection
            subprocess.run(
                [
                    ffmpeg_bin, "-y", "-v", "error",
                    "-f", "lavfi", "-i", "color=c=black:s=320x240:r=24:d=1.2",
                    "-f", "lavfi", "-i", "color=c=white:s=320x240:r=24:d=1.2",
                    "-filter_complex", "[0:v][1:v]concat=n=2:v=1:a=0[v]",
                    "-map", "[v]", "-c:v", "libx264", "-pix_fmt", "yuv420p", clip_b,
                ],
                check=True, timeout=30,
            )

            def _run_tool(params, out_sub):
                events = []
                out_dir = os.path.join(tmpd, out_sub)
                spec = {
                    "job_id": f"job_{out_sub}",
                    "engine": "local_ffmpeg",
                    "recipe": {"id": "local_video_tool", "name": "本地视频工具", "family": "local_tools"},
                    "params": params,
                    "out_dir": out_dir,
                    "prefix": out_sub,
                }
                with mock.patch.object(sr, "emit", side_effect=lambda ev, **kw: events.append((ev, kw))):
                    sr.run_local_ffmpeg_job(spec)
                return events

            # 1. trim
            ev_trim = _run_tool({"op": "trim", "source_video": clip_a, "start_sec": 0.5, "duration_sec": 1.2, "reencode": True}, "trim")
            outs_trim = [kw for ev, kw in ev_trim if ev == "output_ready"]
            self.assertEqual(len(outs_trim), 1)
            self.assertGreater(outs_trim[0]["meta"]["durationSec"], 0.8)

            # 2. split_even
            ev_split = _run_tool({"op": "split_even", "source_video": clip_a, "segment_sec": 1.2, "reencode": True}, "split")
            outs_split = [kw for ev, kw in ev_split if ev == "output_ready"]
            self.assertGreaterEqual(len(outs_split), 2)

            # 3. split_scene (black -> white jump)
            ev_sc = _run_tool({"op": "split_scene", "source_video": clip_b, "scene_threshold": 0.25, "reencode": True}, "scene")
            outs_sc = [kw for ev, kw in ev_sc if ev == "output_ready"]
            self.assertGreaterEqual(len(outs_sc), 2)

            # 4. merge mixed audio + silent clip
            ev_mg = _run_tool({"op": "merge", "videos": [clip_a, clip_b], "target_fps": "24"}, "merge")
            outs_mg = [kw for ev, kw in ev_mg if ev == "output_ready"]
            self.assertEqual(len(outs_mg), 1)
            self.assertGreater(outs_mg[0]["meta"]["durationSec"], 4.0)
            self.assertTrue(outs_mg[0]["meta"]["hasAudio"])


if __name__ == "__main__":
    unittest.main()
