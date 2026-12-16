import json
import os
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import llm_runner as lr


class LlmRunnerTests(unittest.TestCase):
    def test_strip_proxy_env_only_removes_all_proxy(self):
        env = {
            "ALL_PROXY": "socks5h://127.0.0.1:1080",
            "all_proxy": "socks5h://127.0.0.1:1080",
            "HTTP_PROXY": "http://127.0.0.1:7890",
            "PATH": "/usr/bin",
        }
        cleaned = lr.strip_proxy_env(env)
        self.assertNotIn("ALL_PROXY", cleaned)
        self.assertNotIn("all_proxy", cleaned)
        self.assertEqual(cleaned["HTTP_PROXY"], "http://127.0.0.1:7890")
        self.assertEqual(cleaned["PATH"], "/usr/bin")

    def test_validate_session_name(self):
        self.assertEqual(lr.validate_session_name("studio-llm-abcd1234"), "studio-llm-abcd1234")
        for bad in ("studio-l4-12345", "other", "", "  "):
            with self.assertRaises(ValueError):
                lr.validate_session_name(bad)

    def test_build_vllm_args(self):
        spec = {
            "session_name": "studio-llm-test",
            "gpu_type": "T4",
            "hf_repo": "Qwen/Qwen3-4B",
            "served_model_name": "qwen3-4b",
            "max_model_len": 16384,
            "dtype": "float16",
            "port": 8000,
            "tool_call_parser": "hermes",
            "reasoning_parser": "qwen3",
        }
        args = lr.build_vllm_args(spec)
        joined = " ".join(args)
        self.assertIn("--model Qwen/Qwen3-4B", joined)
        self.assertIn("--served-model-name qwen3-4b", joined)
        self.assertIn("--host 127.0.0.1", joined)
        self.assertIn("--port 8000", joined)
        self.assertIn("--dtype float16", joined)
        self.assertIn("--max-model-len 16384", joined)
        self.assertIn("--enable-auto-tool-choice", joined)
        self.assertIn("--tool-call-parser hermes", joined)
        self.assertIn("--reasoning-parser qwen3", joined)

    def test_build_vllm_args_without_optional_parsers(self):
        args = lr.build_vllm_args({
            "hf_repo": "org/model",
            "served_model_name": "m",
            "port": 9000,
            "max_model_len": 4096,
            "dtype": "bfloat16",
        })
        self.assertNotIn("--enable-auto-tool-choice", args)
        self.assertNotIn("--reasoning-parser", args)
        self.assertIn("9000", args)

    def test_remote_bootstrap_script_is_valid_python(self):
        spec = {
            "session_name": "studio-llm-test",
            "gpu_type": "L4",
            "hf_repo": "Qwen/Qwen3-8B",
            "served_model_name": "qwen3-8b",
            "max_model_len": 32768,
            "dtype": "bfloat16",
            "port": 8000,
            "tool_call_parser": "hermes",
            "reasoning_parser": "qwen3",
        }
        script = lr.build_remote_bootstrap_script(spec)
        self.assertIn("GROCK_EVENT:", script)
        self.assertIn("Qwen/Qwen3-8B", script)
        self.assertIn("qwen3-8b", script)
        with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as tf:
            tf.write(script)
            path = tf.name
        try:
            proc = subprocess.run([sys.executable, "-m", "py_compile", path], capture_output=True, text=True)
            self.assertEqual(proc.returncode, 0, proc.stderr)
        finally:
            os.remove(path)

    def test_parse_colab_sessions(self):
        text = "[studio-llm-abc] https://x | Hardware: L4 | Shape: standard | Variant: gpu\n"
        got = lr.parse_colab_sessions(text)
        self.assertEqual(len(got), 1)
        self.assertEqual(got[0]["name"], "studio-llm-abc")
        self.assertEqual(got[0]["hardware"], "L4")


if __name__ == "__main__":
    unittest.main()
