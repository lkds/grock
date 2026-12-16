#!/usr/bin/env python3
"""Grock local model deployment runner.

Drives Google Colab GPUs to serve an open-source model with vLLM, exposing it
only on 127.0.0.1 inside the Colab VM. The Grock gateway then bridges that port
to this machine with `colab ssh --proxy-mode` + OpenSSH local forwarding.

Subcommands:
  bootstrap --spec <json>   Start a Colab GPU session, install/start vLLM, wait
                            until /v1/models answers, then exit (server stays up).
  stop --session <name>     Stop a deployment-managed Colab session.
  status --session <name>   Report whether a deployment session still exists.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from typing import Any, Dict, List, Optional

ALLOWED_SESSION_PREFIX = "studio-llm-"

TRANSIENT_MARKERS = (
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


def strip_proxy_env(base: Optional[Dict[str, str]] = None) -> Dict[str, str]:
    env = dict(os.environ if base is None else base)
    for key in ("ALL_PROXY", "all_proxy"):
        env.pop(key, None)
    return env


def strip_all_proxies(base: Optional[Dict[str, str]] = None) -> Dict[str, str]:
    env = dict(os.environ if base is None else base)
    for key in ("ALL_PROXY", "all_proxy", "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"):
        env.pop(key, None)
    return env


def emit(event: str, **kwargs: Any) -> None:
    payload = {"event": event}
    payload.update(kwargs)
    sys.stdout.write(json.dumps(payload, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def is_transient_error(text: str) -> bool:
    low = (text or "").lower()
    return any(m in low for m in TRANSIENT_MARKERS)


def _kill_proc_group(proc: Optional[subprocess.Popen]) -> None:
    if proc is None:
        return
    try:
        if proc.poll() is not None:
            return
        os.killpg(os.getpgid(proc.pid), signal.SIGTERM)
        try:
            proc.wait(timeout=2)
        except Exception:
            os.killpg(os.getpgid(proc.pid), signal.SIGKILL)
    except Exception:
        try:
            proc.kill()
        except Exception:
            pass


def _run_colab(args: List[str], timeout: Optional[int] = None, check: bool = True) -> subprocess.CompletedProcess:
    cmd = ["colab", "--auth", "adc"] + list(args)
    try:
        proc = subprocess.run(cmd, env=strip_proxy_env(), capture_output=True, text=True, timeout=timeout)
    except FileNotFoundError:
        raise RuntimeError("未找到 colab CLI，请确认已安装 google-colab-cli 并完成 colab --auth adc 登录")
    except subprocess.TimeoutExpired:
        raise RuntimeError(f"colab 命令超时 ({timeout}s): {' '.join(args)}")
    if check and proc.returncode != 0:
        detail = (proc.stderr or proc.stdout or f"rc={proc.returncode}").strip()
        raise RuntimeError(f"colab {' '.join(args)} 失败: {detail}")
    return proc


def parse_colab_sessions(text: str) -> List[Dict[str, str]]:
    sessions: List[Dict[str, str]] = []
    pat = re.compile(r"^\[([^\]]+)\]\s+(\S+)\s*\|\s*Hardware:\s*([^|]+)\|\s*Shape:\s*([^|]+)\|\s*Variant:\s*([^|\n]+)")
    for raw in (text or "").splitlines():
        m = pat.match(raw.strip())
        if not m:
            continue
        sessions.append({
            "name": m.group(1).strip(),
            "endpoint": m.group(2).strip(),
            "hardware": m.group(3).strip(),
            "shape": m.group(4).strip(),
            "variant": m.group(5).strip(),
        })
    return sessions


def list_sessions() -> List[Dict[str, str]]:
    proc = _run_colab(["sessions"], timeout=25, check=False)
    if proc.returncode != 0:
        return []
    return parse_colab_sessions((proc.stdout or "") + "\n" + (proc.stderr or ""))


def validate_session_name(session_name: str) -> str:
    name = (session_name or "").strip()
    if not name.startswith(ALLOWED_SESSION_PREFIX):
        raise ValueError(f"Refusing to manage non-deployment Colab session: {name!r}")
    return name


def _ensure_session(session_name: str, gpu_type: str) -> Dict[str, str]:
    name = validate_session_name(session_name)
    gpu = (gpu_type or "L4").strip().upper()
    sessions = list_sessions()
    for s in sessions:
        if s["name"] == name:
            return s

    last_err = ""
    for attempt in range(1, 4):
        emit("stage", status="starting_gpu", label=f"分配 Colab {gpu} 显卡 (第 {attempt} 次)…", pct=10)
        proc = _run_colab(["new", "--gpu", gpu, "-s", name], timeout=180, check=False)
        if proc.returncode == 0:
            return {"name": name, "hardware": gpu}
        combined = (proc.stderr or "") + "\n" + (proc.stdout or "")
        if "412" in combined or "TooManyAssignments" in combined:
            raise RuntimeError("已达 Google Colab 并发显卡上限 (HTTP 412)，请先停止一张空闲显卡后再试")
        last_err = combined.strip() or f"colab new rc={proc.returncode}"
        if ("503" in combined or "502" in combined or "504" in combined) and attempt < 3:
            emit("stage", status="starting_gpu", label=f"Colab {gpu} 集群繁忙，稍后重试 (第 {attempt + 1} 次)…", pct=10)
            time.sleep(20)
            continue
        break
    raise RuntimeError(f"无法分配 Colab {gpu} 显卡: {last_err}")


def build_vllm_args(spec: Dict[str, Any]) -> List[str]:
    """Build the vLLM CLI arguments from a deployment spec (pure, testable)."""
    model_id = str(spec.get("served_model_name") or spec.get("model_id") or "").strip()
    hf_repo = str(spec.get("hf_repo") or "").strip()
    port = int(spec.get("port") or 8000)
    ctx = int(spec.get("max_model_len") or 32768)
    dtype = str(spec.get("dtype") or "bfloat16").strip()
    gpu_util = float(spec.get("gpu_memory_utilization") or 0.90)

    args: List[str] = [
        "--model", hf_repo,
        "--served-model-name", model_id,
        "--host", "127.0.0.1",
        "--port", str(port),
        "--dtype", dtype,
        "--max-model-len", str(ctx),
        "--gpu-memory-utilization", f"{gpu_util:.2f}",
    ]
    tool_parser = str(spec.get("tool_call_parser") or "").strip()
    if tool_parser:
        args += ["--enable-auto-tool-choice", "--tool-call-parser", tool_parser]
    reasoning_parser = str(spec.get("reasoning_parser") or "").strip()
    if reasoning_parser:
        args += ["--reasoning-parser", reasoning_parser]
    if spec.get("trust_remote_code"):
        args.append("--trust-remote-code")
    for extra in spec.get("extra_args") or []:
        if str(extra).strip():
            args.append(str(extra))
    return args


def build_remote_bootstrap_script(spec: Dict[str, Any]) -> str:
    """Render the Python script executed inside the Colab kernel."""
    cfg = {
        "model_id": str(spec.get("served_model_name") or spec.get("model_id") or ""),
        "hf_repo": str(spec.get("hf_repo") or ""),
        "port": int(spec.get("port") or 8000),
        "serve_args": build_vllm_args(spec),
    }
    cfg_json = json.dumps(cfg, ensure_ascii=False)
    return f'''import json, os, shutil, subprocess, sys, time, urllib.request

CFG = json.loads({cfg_json!r})

def emit(event, **kw):
    payload = {{"event": event}}
    payload.update(kw)
    print("GROCK_EVENT:" + json.dumps(payload, ensure_ascii=False), flush=True)

def log_tail(path, limit=220):
    try:
        with open(path, "r", encoding="utf-8", errors="replace") as f:
            lines = [ln.strip() for ln in f.read().splitlines() if ln.strip()]
        return lines[-1][:limit] if lines else ""
    except OSError:
        return ""

def log_tail_lines(path, count=6, limit=600):
    try:
        with open(path, "r", encoding="utf-8", errors="replace") as f:
            lines = [ln.strip() for ln in f.read().splitlines() if ln.strip()]
        return " | ".join(lines[-count:])[:limit]
    except OSError:
        return ""

def probe(port):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({{}}))
    try:
        with opener.open(f"http://127.0.0.1:{{port}}/v1/models", timeout=3) as r:
            return r.status == 200
    except Exception:
        return False

def main():
    emit("stage", status="starting_server", label="检查 Colab GPU 环境…", pct=20)
    gpu_info = ""
    try:
        p = subprocess.run(["nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader"],
                           capture_output=True, text=True, timeout=30)
        gpu_info = (p.stdout or "").strip().splitlines()[0] if p.stdout.strip() else "unknown GPU"
    except Exception as exc:
        raise RuntimeError(f"无法检测 GPU: {{exc}}")
    emit("stage", status="starting_server", label=f"GPU 就绪: {{gpu_info}}，检查 vLLM…", pct=25)

    have_vllm = False
    try:
        p = subprocess.run([sys.executable, "-c", "import vllm"], capture_output=True, text=True, timeout=60)
        have_vllm = p.returncode == 0
    except Exception:
        have_vllm = False

    if not have_vllm:
        emit("stage", status="installing", label="首次安装 vLLM 运行环境（约 2–5 分钟）…", pct=35)
        log_path = "/content/grock_vllm_install.log"
        with open(log_path, "w") as logf:
            proc = subprocess.Popen([sys.executable, "-m", "pip", "install", "-q", "vllm"],
                                    stdin=subprocess.DEVNULL, stdout=logf, stderr=subprocess.STDOUT,
                                    start_new_session=True)
            last = time.time()
            while proc.poll() is None:
                time.sleep(5)
                if time.time() - last >= 20:
                    last = time.time()
                    emit("stage", status="installing", label="仍在安装 vLLM…", pct=40)
            if proc.returncode != 0:
                raise RuntimeError("pip install vllm 失败: " + log_tail(log_path, 400))
        emit("stage", status="installing", label="vLLM 安装完成", pct=50)

    vllm_bin = shutil.which("vllm")
    server_log = "/content/grock_vllm_server.log"
    if vllm_bin:
        cmd = [vllm_bin, "serve"] + CFG["serve_args"]
    else:
        cmd = [sys.executable, "-m", "vllm.entrypoints.openai.api_server"] + CFG["serve_args"]

    emit("stage", status="starting_server", label=f"启动 vLLM 加载模型 {{CFG['model_id']}}（首次会下载权重）…", pct=60)
    logf = open(server_log, "w")
    proc = subprocess.Popen(cmd, stdin=subprocess.DEVNULL, stdout=logf, stderr=subprocess.STDOUT,
                            start_new_session=True, close_fds=True)

    deadline = time.time() + 2400
    last_emit = 0.0
    while time.time() < deadline:
        if proc.poll() is not None:
            raise RuntimeError("vLLM 进程提前退出: " + log_tail_lines(server_log))
        if probe(CFG["port"]):
            emit("stage", status="starting_server", label="模型服务已就绪", pct=90)
            emit("ready", model=CFG["model_id"], base_url=f"http://127.0.0.1:{{CFG['port']}}/v1")
            return
        now = time.time()
        if now - last_emit >= 15:
            last_emit = now
            tail = log_tail(server_log)
            msg = "下载/加载模型中…" + (f" {{tail}}" if tail else "")
            emit("stage", status="starting_server", label=msg, pct=70)
        time.sleep(3)
    raise RuntimeError("等待 vLLM 就绪超时 (40 分钟)")

if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        print("GROCK_EVENT:" + json.dumps({{"event": "error", "error": str(exc)}}, ensure_ascii=False), flush=True)
        sys.exit(1)
'''


LLAMA_FALLBACK_TAG = "b13360"
_LLAMA_RELEASE_CACHE: Optional[Dict[str, str]] = None


def build_llama_server_args(spec: Dict[str, Any], main_model_path: str) -> List[str]:
    """Build llama-server arguments (pure, testable)."""
    model_id = str(spec.get("model_id") or spec.get("served_model_name") or "").strip()
    port = int(spec.get("port") or 8000)
    ctx = int(spec.get("max_model_len") or 32768)
    ngl = int(spec.get("n_gpu_layers") or 99)
    args: List[str] = [
        "-m", main_model_path,
        "--host", "127.0.0.1",
        "--port", str(port),
        "-ngl", str(ngl),
        "-c", str(ctx),
        "--parallel", "1",
        "--jinja",
        "--alias", model_id,
    ]
    mmproj = str(spec.get("mmproj_file") or "").strip()
    if mmproj:
        mm_path = os.path.join(os.path.dirname(main_model_path), os.path.basename(mmproj))
        args += ["--mmproj", mm_path]
    for extra in spec.get("llama_extra_args") or []:
        if str(extra).strip():
            args.append(str(extra))
    return args


def resolve_llama_release(force_refresh: bool = False) -> Dict[str, str]:
    """Find the latest llama.cpp release with a Linux CUDA x64 prebuilt binary."""
    global _LLAMA_RELEASE_CACHE
    if _LLAMA_RELEASE_CACHE is not None and not force_refresh:
        return dict(_LLAMA_RELEASE_CACHE)

    fallback = {
        "tag": LLAMA_FALLBACK_TAG,
        "llama_url": f"https://github.com/ggml-org/llama.cpp/releases/download/{LLAMA_FALLBACK_TAG}/llama-{LLAMA_FALLBACK_TAG}-bin-ubuntu-cuda-12.8-x64.tar.gz",
        "cudart_url": f"https://github.com/ggml-org/llama.cpp/releases/download/{LLAMA_FALLBACK_TAG}/cudart-llama-{LLAMA_FALLBACK_TAG}-bin-ubuntu-cuda-12.8-x64.tar.gz",
    }
    try:
        import urllib.request

        req = urllib.request.Request(
            "https://api.github.com/repos/ggml-org/llama.cpp/releases?per_page=15",
            headers={"User-Agent": "grock-llm-runner"},
        )
        # Host side may need the ambient HTTP(S)_PROXY; the Colab-side downloads
        # bypass proxies explicitly.
        with urllib.request.urlopen(req, timeout=15) as r:
            releases = json.load(r)
        for rel in releases:
            assets = {a.get("name", ""): a.get("browser_download_url", "") for a in rel.get("assets", [])}
            for name, url in assets.items():
                if re.match(r"^llama-b\d+-bin-ubuntu-cuda-(12\.8|13\.5)-x64\.tar\.gz$", name):
                    cudart_name = name.replace("llama-b", "cudart-llama-b", 1)
                    resolved = {"tag": rel.get("tag_name", ""), "llama_url": url, "cudart_url": assets.get(cudart_name, "")}
                    _LLAMA_RELEASE_CACHE = resolved
                    return dict(resolved)
    except Exception:
        pass
    _LLAMA_RELEASE_CACHE = fallback
    return dict(fallback)


def build_remote_llama_script(spec: Dict[str, Any], release: Dict[str, str]) -> str:
    """Render the llama.cpp bootstrap script executed inside the Colab kernel."""
    model_id = str(spec.get("model_id") or spec.get("served_model_name") or "").strip()
    files = [str(f) for f in (spec.get("gguf_files") or [])]
    sizes = [int(x) for x in (spec.get("gguf_sizes") or [])]
    while len(sizes) < len(files):
        sizes.append(0)
    local_dir = f"/content/grock_models/{model_id}"
    main_path = local_dir + "/" + os.path.basename(files[0])
    serve_args = build_llama_server_args(spec, main_path)
    mmproj_file = str(spec.get("mmproj_file") or "").strip()
    if mmproj_file:
        files.append(mmproj_file)
        sizes.append(int(spec.get("mmproj_size") or 0))
    cfg = {
        "model_id": model_id,
        "gguf_repo": str(spec.get("gguf_repo") or ""),
        "gguf_files": files,
        "gguf_sizes": sizes,
        "local_dir": local_dir,
        "serve_args": serve_args,
        "port": int(spec.get("port") or 8000),
        "llama_url": release.get("llama_url", ""),
        "cudart_url": release.get("cudart_url", ""),
        "tag": release.get("tag", ""),
    }
    cfg_json = json.dumps(cfg, ensure_ascii=False)
    return f'''import json, os, shutil, subprocess, sys, tarfile, time, urllib.request

CFG = json.loads({cfg_json!r})

def emit(event, **kw):
    payload = {{"event": event}}
    payload.update(kw)
    print("GROCK_EVENT:" + json.dumps(payload, ensure_ascii=False), flush=True)

def opener():
    return urllib.request.build_opener(urllib.request.ProxyHandler({{}}))

def log_tail(path, limit=220):
    try:
        with open(path, "r", encoding="utf-8", errors="replace") as f:
            lines = [ln.strip() for ln in f.read().splitlines() if ln.strip()]
        return lines[-1][:limit] if lines else ""
    except OSError:
        return ""

def log_tail_lines(path, count=6, limit=600):
    try:
        with open(path, "r", encoding="utf-8", errors="replace") as f:
            lines = [ln.strip() for ln in f.read().splitlines() if ln.strip()]
        return " | ".join(lines[-count:])[:limit]
    except OSError:
        return ""

def probe(port):
    try:
        with opener().open(f"http://127.0.0.1:{{port}}/v1/models", timeout=3) as r:
            return r.status == 200
    except Exception:
        return False

def download(url, dest, label, pct_base, pct_span, expected_size=0):
    os.makedirs(os.path.dirname(dest), exist_ok=True)
    part = dest + ".part"
    existing = os.path.getsize(part) if os.path.exists(part) else 0
    if expected_size > 0 and os.path.exists(dest) and os.path.getsize(dest) == expected_size:
        emit("stage", status="starting_server", label=f"复用已下载 {{label}}", pct=pct_base + pct_span)
        return
    if os.path.exists(dest) and expected_size > 0 and os.path.getsize(dest) > 0:
        if os.path.getsize(dest) == expected_size:
            return
        os.replace(dest, part)
        existing = os.path.getsize(part)
    headers = {{"User-Agent": "grock-llm-runner"}}
    if existing > 0:
        headers["Range"] = f"bytes={{existing}}-"
    req = urllib.request.Request(url, headers=headers)
    last_emit = 0.0
    with opener().open(req, timeout=120) as r:
        mode = "ab" if existing > 0 and getattr(r, "status", 200) == 206 else "wb"
        total = expected_size or (existing + int(r.headers.get("Content-Length") or 0))
        written = existing if mode == "ab" else 0
        with open(part, mode) as f:
            while True:
                chunk = r.read(8 * 1024 * 1024)
                if not chunk:
                    break
                f.write(chunk)
                written += len(chunk)
                now = time.time()
                if now - last_emit >= 10:
                    last_emit = now
                    frac = (written / total) if total > 0 else 0
                    pct = int(pct_base + pct_span * max(0.0, min(1.0, frac)))
                    emit("stage", status="starting_server", label=f"下载 {{label}} {{written // (1024*1024)}}/{{max(1, total // (1024*1024))}} MB…", pct=pct)
    os.replace(part, dest)
    if expected_size > 0 and os.path.getsize(dest) != expected_size:
        raise RuntimeError(f"下载 {{label}} 大小不匹配: {{os.path.getsize(dest)}} != {{expected_size}}")

def find_llama_server(root):
    for dirpath, _, filenames in os.walk(root):
        if "llama-server" in filenames:
            return os.path.join(dirpath, "llama-server")
    return ""

def ensure_llama_binary():
    bin_root = "/content/llama_bin"
    exe = find_llama_server(bin_root) if os.path.isdir(bin_root) else ""
    if exe:
        return exe
    os.makedirs(bin_root, exist_ok=True)
    for url, label in ((CFG.get("llama_url"), "llama.cpp 运行时"), (CFG.get("cudart_url"), "CUDA 运行时库")):
        if not url:
            continue
        tar_path = os.path.join(bin_root, os.path.basename(url))
        download(url, tar_path, label, 15, 8)
        with tarfile.open(tar_path, "r:gz") as tf:
            tf.extractall(bin_root)
        try:
            os.remove(tar_path)
        except OSError:
            pass
    exe = find_llama_server(bin_root)
    if not exe:
        raise RuntimeError("解压后未找到 llama-server 可执行文件")
    os.chmod(exe, 0o755)
    return exe

def build_env(bbin_root):
    env = dict(os.environ)
    libs = []
    for dirpath, _, filenames in os.walk(bbin_root):
        if any(fn.endswith(".so") or ".so." in fn for fn in filenames):
            libs.append(dirpath)
    # The NVIDIA driver library lives outside the default loader path on Colab;
    # without it libggml-cuda.so fails to load and llama.cpp silently falls back
    # to CPU-only inference.
    for extra in ("/usr/lib64-nvidia", "/usr/local/nvidia/lib64"):
        if os.path.isdir(extra) and extra not in libs:
            libs.append(extra)
    if libs:
        env["LD_LIBRARY_PATH"] = ":".join(libs + ([env["LD_LIBRARY_PATH"]] if env.get("LD_LIBRARY_PATH") else []))
    return env

def main():
    emit("stage", status="starting_server", label="检查 Colab GPU 环境…", pct=10)
    try:
        p = subprocess.run(["nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader"],
                           capture_output=True, text=True, timeout=30)
        gpu_info = (p.stdout or "").strip().splitlines()[0] if p.stdout.strip() else "unknown GPU"
    except Exception as exc:
        raise RuntimeError(f"无法检测 GPU: {{exc}}")
    emit("stage", status="starting_server", label=f"GPU 就绪: {{gpu_info}}，准备 llama.cpp ({{CFG.get('tag') or 'release'}})…", pct=15)

    exe = ensure_llama_binary()
    env = build_env("/content/llama_bin")

    total_pct = 25
    file_span = 45
    for idx, (rel, size) in enumerate(zip(CFG["gguf_files"], CFG["gguf_sizes"])):
        name = os.path.basename(rel)
        dest = os.path.join(CFG["local_dir"], name)
        url = f"https://huggingface.co/{{CFG['gguf_repo']}}/resolve/main/{{rel}}"
        download(url, dest, name, total_pct + (file_span * idx // max(1, len(CFG["gguf_files"]))), file_span // max(1, len(CFG["gguf_files"])), expected_size=int(size or 0))

    main_model = os.path.join(CFG["local_dir"], os.path.basename(CFG["gguf_files"][0]))
    server_log = "/content/grock_llama_server.log"
    emit("stage", status="starting_server", label=f"启动 llama-server 加载 {{CFG['model_id']}}…", pct=75)
    logf = open(server_log, "w")
    serve_args = list(CFG["serve_args"])
    if "-t" not in serve_args and "--threads" not in serve_args:
        serve_args += ["-t", str(max(1, min(4, os.cpu_count() or 1)))]
    cmd = [exe] + serve_args
    proc = subprocess.Popen(cmd, stdin=subprocess.DEVNULL, stdout=logf, stderr=subprocess.STDOUT,
                            start_new_session=True, close_fds=True, env=env)

    deadline = time.time() + 2400
    last_emit = 0.0
    while time.time() < deadline:
        if proc.poll() is not None:
            raise RuntimeError("llama-server 提前退出: " + log_tail_lines(server_log))
        if probe(CFG["port"]):
            emit("stage", status="starting_server", label="模型服务已就绪", pct=92)
            emit("ready", model=CFG["model_id"], base_url=f"http://127.0.0.1:{{CFG['port']}}/v1")
            return
        now = time.time()
        if now - last_emit >= 15:
            last_emit = now
            tail = log_tail(server_log)
            emit("stage", status="starting_server", label="加载模型中…" + (f" {{tail}}" if tail else ""), pct=80)
        time.sleep(3)
    raise RuntimeError("等待 llama-server 就绪超时 (40 分钟)")

if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        emit("error", error=str(exc))
        sys.exit(1)
'''


def _run_colab_exec_streaming(
    session_name: str,
    script_path: str,
    overall_timeout: int = 2700,
    idle_timeout: int = 420,
) -> None:
    """Run a Python file in the Colab kernel, forwarding GROCK_EVENT lines."""
    import select

    cmd = ["colab", "--auth", "adc", "exec", "-s", session_name, "--timeout", "0", "-f", script_path]
    proc = subprocess.Popen(
        cmd,
        env=strip_proxy_env(),
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=False,
        start_new_session=True,
    )
    assert proc.stdout is not None
    fd = proc.stdout.fileno()
    buf = b""
    started_at = time.monotonic()
    last_output_at = started_at

    def handle_line(raw: bytes) -> None:
        text = raw.decode("utf-8", errors="replace").rstrip("\r\n")
        marker = text.find("GROCK_EVENT:")
        if marker >= 0:
            try:
                ev = json.loads(text[marker + len("GROCK_EVENT:"):])
                if isinstance(ev, dict):
                    emit(ev.get("event") or "stage", **{k: v for k, v in ev.items() if k != "event"})
                return
            except Exception:
                pass
        if text.strip():
            sys.stderr.write(text + "\n")
            sys.stderr.flush()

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
            if proc.poll() is not None and fd not in rlist:
                r2, _, _ = select.select([fd], [], [], 0.05)
                if not r2:
                    if buf:
                        handle_line(buf)
                        buf = b""
                    break
            if now - started_at > overall_timeout:
                _kill_proc_group(proc)
                raise RuntimeError(f"Colab 部署执行超时 ({overall_timeout}s)")
            if now - last_output_at > idle_timeout:
                _kill_proc_group(proc)
                raise RuntimeError(f"Colab 部署长时间无响应 ({idle_timeout}s)")
    finally:
        try:
            proc.stdout.close()
        except Exception:
            pass
        _kill_proc_group(proc)

    rc = proc.wait()
    if rc != 0:
        raise RuntimeError(f"Colab 部署脚本失败 (rc={rc})")


def cmd_bootstrap(spec_path: str) -> None:
    with open(spec_path, "r", encoding="utf-8") as f:
        spec = json.load(f)
    session_name = validate_session_name(str(spec.get("session_name") or ""))
    gpu_type = str(spec.get("gpu_type") or "L4").strip().upper()

    _ensure_session(session_name, gpu_type)
    emit("stage", status="installing", label="上传部署脚本到 Colab…", pct=15)

    engine = str(spec.get("engine") or "vllm").strip().lower()
    if engine == "llama_cpp":
        release = spec.get("llama_release") or resolve_llama_release()
        remote_script = build_remote_llama_script(spec, release)
    else:
        remote_script = build_remote_bootstrap_script(spec)
    tmp_path = ""
    try:
        with tempfile.NamedTemporaryFile("w", suffix=".py", delete=False, encoding="utf-8") as tf:
            tf.write(remote_script)
            tmp_path = tf.name
        _run_colab_exec_streaming(session_name, tmp_path)
    finally:
        if tmp_path and os.path.exists(tmp_path):
            try:
                os.remove(tmp_path)
            except OSError:
                pass

    model_id = str(spec.get("served_model_name") or spec.get("model_id") or "")
    port = int(spec.get("port") or 8000)
    emit("ready", model=model_id, base_url=f"http://127.0.0.1:{port}/v1")


def cmd_stop(session_name: str) -> None:
    name = validate_session_name(session_name)
    _run_colab(["stop", "-s", name], timeout=45, check=True)
    emit("stopped", session=name)


def cmd_status(session_name: str) -> None:
    name = validate_session_name(session_name)
    for s in list_sessions():
        if s["name"] == name:
            emit("status", exists=True, session=name, hardware=s.get("hardware", ""))
            return
    emit("status", exists=False, session=name)


def main(argv: Optional[List[str]] = None) -> int:
    parser = argparse.ArgumentParser(description="Grock local model deployment runner")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_boot = sub.add_parser("bootstrap", help="Start a Colab GPU model server")
    p_boot.add_argument("--spec", required=True)

    p_stop = sub.add_parser("stop", help="Stop a deployment-managed Colab session")
    p_stop.add_argument("--session", required=True)

    p_status = sub.add_parser("status", help="Check whether a deployment session exists")
    p_status.add_argument("--session", required=True)

    args = parser.parse_args(argv)
    try:
        if args.cmd == "bootstrap":
            cmd_bootstrap(args.spec)
        elif args.cmd == "stop":
            cmd_stop(args.session)
        elif args.cmd == "status":
            cmd_status(args.session)
        return 0
    except Exception as exc:
        emit("error", error=str(exc))
        return 1


if __name__ == "__main__":
    sys.exit(main())
