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


if __name__ == "__main__":
    unittest.main()
