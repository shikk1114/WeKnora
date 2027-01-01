"""Run native document converters without network access or service secrets."""

import glob
import logging
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import List, Optional

logger = logging.getLogger(__name__)


def _windows_registry_soffice_paths() -> List[str]:
    """Read candidate soffice.exe paths from the Windows registry."""
    if os.name != "nt":
        return []
    try:
        import winreg
    except ImportError:  # pragma: no cover - non-Windows interpreters
        return []

    keys = [
        (
            winreg.HKEY_LOCAL_MACHINE,
            r"SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\soffice.exe",
        ),
        (
            winreg.HKEY_LOCAL_MACHINE,
            r"SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\App Paths\soffice.exe",
        ),
        (
            winreg.HKEY_CURRENT_USER,
            r"SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\soffice.exe",
        ),
    ]
    found: List[str] = []
    for hive, key in keys:
        try:
            with winreg.OpenKey(hive, key) as handle:
                value, _ = winreg.QueryValueEx(handle, None)
        except OSError:
            continue
        if value:
            found.append(str(value).strip().strip('"'))
    return found


def _windows_libreoffice_scan_paths() -> List[str]:
    """Scan common install roots for versioned LibreOffice directories."""
    if os.name != "nt":
        return []

    roots = set()
    for env_name in ("PROGRAMFILES", "PROGRAMFILES(X86)", "PROGRAMW6432"):
        value = os.environ.get(env_name)
        if value:
            roots.add(value)
    for letter in "CDEFGHIJ":
        for sub in (r"Program Files", r"Program Files (x86)", ""):
            candidate = f"{letter}:\\{sub}" if sub else f"{letter}:\\"
            try:
                if os.path.isdir(candidate):
                    roots.add(candidate)
            except OSError:
                continue

    found: List[str] = []
    for root in roots:
        for pattern in (
            "LibreOffice*/program/soffice.exe",
            "LibreOffice/program/soffice.exe",
            "OpenOffice*/program/soffice.exe",
        ):
            try:
                found.extend(glob.glob(os.path.join(root, pattern)))
            except OSError:
                continue
    return found


def find_soffice() -> Optional[str]:
    """Locate a LibreOffice/OpenOffice binary for every office converter.

    All converters (.doc/.xls/.ppt/media) share this one discovery path so a
    install location that one of them can find is never invisible to the
    others. On Windows the `which` binary is absent, so only `shutil.which`
    (portable) is used there instead of shelling out.
    """
    candidates = [
        # Linux
        "/usr/bin/soffice",
        "/usr/lib/libreoffice/program/soffice",
        "/opt/libreoffice25.2/program/soffice",
        # macOS
        "/Applications/LibreOffice.app/Contents/MacOS/soffice",
        # Windows fixed locations
        "C:\\Program Files\\LibreOffice\\program\\soffice.exe",
        "C:\\Program Files (x86)\\LibreOffice\\program\\soffice.exe",
        "D:\\Program Files\\LibreOffice\\program\\soffice.exe",
        "D:\\Program Files (x86)\\LibreOffice\\program\\soffice.exe",
    ]
    candidates.extend(
        os.environ.get(name, "").strip().strip('"')
        for name in ("LIBREOFFICE_PATH", "SOFFICE_PATH")
    )
    candidates.extend(_windows_registry_soffice_paths())
    candidates.extend(_windows_libreoffice_scan_paths())

    for path in candidates:
        if path and os.path.exists(path):
            return path

    path_on_path = shutil.which("soffice")
    if path_on_path:
        return path_on_path
    logger.warning("soffice not found; office conversion will be skipped")
    return None


class SandboxExecutor:
    def __init__(self, default_timeout: int = 60):
        self.default_timeout = default_timeout

    def execute_in_sandbox(self, cmd: list[str]) -> tuple:
        if sys.platform == "linux":
            launcher = [
                sys.executable,
                "-I",
                "-S",
                str(Path(__file__).with_name("offline_exec.py")),
            ]
        elif sys.platform == "darwin":
            launcher = [
                "/usr/bin/sandbox-exec",
                "-p",
                "(version 1)(allow default)(deny network*)",
            ]
        elif sys.platform == "win32":
            # Windows has no equivalent of sandbox-exec / `python -I -S`. The
            # converters here are local native binaries (soffice.exe,
            # antiword.exe), so fall back to direct execution while keeping the
            # same sealed environment: only the variables the OS needs are
            # passed through and every user-level directory is redirected to a
            # throwaway temp home. Network isolation is therefore not kernel
            # enforced on this platform; it relies on invoking known local
            # offline converters with no network arguments. Without this branch
            # legacy .doc/.xls/.ppt conversion failed outright on Windows.
            launcher = []
        else:
            raise RuntimeError(
                "Offline document conversion is unavailable on this platform"
            )
        passthrough = ("PATH", "LANG", "LC_ALL", "TZ", "OPENSSL_armcap")
        if sys.platform == "win32":
            passthrough += (
                "SystemRoot",
                "windir",
                "COMSPEC",
                "PATHEXT",
                "PROCESSOR_ARCHITECTURE",
                "NUMBER_OF_PROCESSORS",
            )
        with tempfile.TemporaryDirectory() as home:
            env = {k: os.environ[k] for k in passthrough if k in os.environ}
            env.update(
                HOME=home, TMPDIR=home, XDG_CACHE_HOME=home, XDG_CONFIG_HOME=home
            )
            if sys.platform == "win32":
                env.update(
                    TEMP=home,
                    TMP=home,
                    USERPROFILE=home,
                    APPDATA=home,
                    LOCALAPPDATA=home,
                )
            return self._run(launcher + cmd, env)

    def _run(self, cmd, env):
        is_posix = os.name == "posix"
        process = subprocess.Popen(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            # On POSIX, start a fresh group so a timed-out command can be
            # terminated together with children it spawned (e.g. soffice.bin).
            start_new_session=is_posix,
        )
        # On POSIX start_new_session makes the direct child the group leader, so
        # retain this ID even if the direct child exits before cleanup starts.
        process_group_id = process.pid if is_posix else None

        try:
            stdout, stderr = process.communicate(timeout=self.default_timeout)
            return stdout, stderr, process.returncode
        except subprocess.TimeoutExpired:
            # Terminate the POSIX process group (or the direct child elsewhere),
            # then reap with a bounded wait. Do not drain pipes here:
            # communicate() waits for EOF and can hang if a descendant left
            # the group (setsid) or otherwise kept a PIPE writer open.
            try:
                self._kill_timed_out_command(process, process_group_id)
            finally:
                self._reap_timed_out_process(process)
            raise RuntimeError(
                f"Command execution timeout after {self.default_timeout} seconds"
            )

    def _kill_timed_out_command(
        self, process: subprocess.Popen, process_group_id: Optional[int]
    ) -> None:
        if process_group_id is None:
            # Windows: soffice.exe hands the real work to soffice.bin, so killing
            # only the direct child leaves the converter running. taskkill /T
            # terminates the whole tree; fall back to kill() if it is missing.
            if sys.platform == "win32":
                try:
                    subprocess.run(
                        ["taskkill", "/F", "/T", "/PID", str(process.pid)],
                        stdout=subprocess.DEVNULL,
                        stderr=subprocess.DEVNULL,
                        timeout=10,
                        check=False,
                    )
                    return
                except (OSError, subprocess.SubprocessError):
                    logger.warning(
                        "taskkill failed for timed-out pid=%s, falling back to kill",
                        process.pid,
                    )
            try:
                process.kill()
            except OSError:
                pass
            return

        self._signal_process_group(process_group_id, signal.SIGTERM)
        grace_period = 0.5
        grace_deadline = time.monotonic() + grace_period
        try:
            process.wait(timeout=grace_period)
        except subprocess.TimeoutExpired:
            pass
        remaining_grace_period = grace_deadline - time.monotonic()
        if remaining_grace_period > 0:
            time.sleep(remaining_grace_period)
        # The direct child can exit after SIGTERM while a descendant
        # ignores it. Always finish the grace period with SIGKILL.
        self._signal_process_group(process_group_id, signal.SIGKILL)

    @staticmethod
    def _signal_process_group(process_group_id: int, sig: int) -> None:
        try:
            os.killpg(process_group_id, sig)
        except OSError:
            pass

    @staticmethod
    def _reap_timed_out_process(
        process: subprocess.Popen, timeout: float = 1.0
    ) -> None:
        try:
            process.wait(timeout=timeout)
        except subprocess.TimeoutExpired:
            try:
                process.kill()
            except OSError:
                pass
            try:
                process.wait(timeout=timeout)
            except subprocess.TimeoutExpired:
                logger.warning(
                    "Timed-out command pid=%s did not exit after SIGKILL",
                    process.pid,
                )
        finally:
            for pipe in (process.stdout, process.stderr):
                if pipe is not None:
                    try:
                        pipe.close()
                    except OSError:
                        pass
