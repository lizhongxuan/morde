#!/usr/bin/env python3
"""Fail closed if the configured local DSH image differs from the candidate Runtime."""

import argparse
import hashlib
import json
import os
import pathlib
import platform
import re
import select
import signal
import shlex
import stat
import subprocess
import sys
import tarfile
import time


class CheckError(Exception):
    pass


ROOT_FILES = ("bin.mjs", "bin-account.mjs", "smoke-account-runtime.mjs", "package.json", "package-lock.json")
MAX_FILE_BYTES = 8 * 1024 * 1024
MAX_TOTAL_BYTES = 32 * 1024 * 1024
MAX_ARCHIVE_BYTES = 48 * 1024 * 1024
IMAGE = re.compile(r"[a-z0-9][a-z0-9._:/-]*@sha256:[0-9a-f]{64}\Z")
SOCKET = re.compile(r"unix:///[A-Za-z0-9._/-]+\Z")
CONTAINER_ID = re.compile(r"[a-f0-9]{12,64}\Z")


def scalar(value):
    value = value.strip()
    if value and value[0] in "\"'":
        if len(value) < 2 or value[-1] != value[0] or "\\" in value:
            raise CheckError("unsupported quoted Cloud DSH config value")
        value = value[1:-1]
    elif " #" in value:
        value = value.split(" #", 1)[0].rstrip()
    if any(c in value for c in "\r\n\t"):
        raise CheckError("unsupported Cloud DSH config value")
    return value


def config_fields(path):
    """Accept the deployment's simple YAML shape; reject ambiguous alternatives."""
    values = {"cloud_dsh": {}, "storage": {}}
    section = ""
    seen = set()
    for raw in path.read_text(encoding="utf-8").splitlines():
        if not raw.strip() or raw.lstrip().startswith("#"):
            continue
        if raw[0] not in " \t":
            section = raw[:-1] if raw in ("cloud_dsh:", "storage:") else ""
            if section:
                if section in seen:
                    raise CheckError("duplicate Docker config section")
                seen.add(section)
            elif raw.startswith(("cloud_dsh:", "storage:")):
                raise CheckError("unsupported Docker config section")
            continue
        if not section:
            continue
        if "\t" in raw[:len(raw) - len(raw.lstrip())]:
            raise CheckError("unsupported Cloud DSH indentation")
        stripped = raw.lstrip()
        indent = len(raw) - len(stripped)
        if indent != 2:
            continue
        key, separator, value = stripped.partition(":")
        if not separator or key == "<<":
            raise CheckError("unsupported Cloud DSH config syntax")
        relevant = ((section == "cloud_dsh" and key in ("enabled", "docker_host", "image", "script_path")) or
                    (section == "storage" and key == "docker_host"))
        if relevant:
            if key in values[section]:
                raise CheckError("duplicate Cloud DSH setting")
            values[section][key] = scalar(value)
    if seen != {"cloud_dsh", "storage"}:
        raise CheckError("Cloud DSH or storage config section is missing")
    return values


def value_from_env(path, key):
    if key not in ("CH_CLOUD_DSH_IMAGE", "CH_DOCKER_HOST"):
        raise CheckError("unsupported environment setting")
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) != 0o600:
        raise CheckError("environment file must be owned by the deploy user and mode 0600")
    found = []
    for line in path.read_text(encoding="utf-8").splitlines():
        if re.match(rf"\s*{key}\b", line):
            match = re.fullmatch(rf"{key}=(.*)", line)
            if not match:
                raise CheckError("invalid Docker environment assignment")
            found.append(scalar(match.group(1)))
    if len(found) != 1:
        raise CheckError("Docker environment assignment is missing or duplicated")
    return found[0]


def source_files(root):
    runtime = root / "runtime" / "morde-cloud-runtime"
    source = runtime / "src"
    if not source.is_dir() or source.is_symlink():
        raise CheckError("candidate Runtime source directory is missing")
    paths = [runtime / name for name in ROOT_FILES]
    for directory, dirs, files in os.walk(source, followlinks=False):
        for name in dirs:
            if (pathlib.Path(directory) / name).is_symlink():
                raise CheckError("candidate Runtime contains a symlink")
        paths.extend(pathlib.Path(directory) / name for name in files)
    if len(paths) == len(ROOT_FILES):
        raise CheckError("candidate Runtime source directory is empty")
    result = {}
    total = 0
    for path in paths:
        info = path.lstat()
        if not stat.S_ISREG(info.st_mode) or info.st_size > MAX_FILE_BYTES:
            raise CheckError("candidate Runtime contains an unsupported file")
        total += info.st_size
        if total > MAX_TOTAL_BYTES:
            raise CheckError("candidate Runtime is too large to check")
        result[path.relative_to(runtime).as_posix()] = hashlib.sha256(path.read_bytes()).hexdigest()
    return result


def docker(args, timeout=60):
    # Do not inherit Docker contexts, credentials, proxy configuration, or secrets.
    return subprocess.run(["docker", *args], stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                          check=True, timeout=timeout, env={"PATH": os.environ.get("PATH", "")})


class BoundedPipe:
    def __init__(self, stream):
        self.stream = stream
        self.deadline = time.monotonic() + 60
        self.consumed = 0

    def read(self, amount):
        remaining = self.deadline - time.monotonic()
        if remaining <= 0 or not select.select([self.stream], [], [], remaining)[0]:
            raise CheckError("Runtime image read timed out")
        data = os.read(self.stream.fileno(), amount)
        self.consumed += len(data)
        if self.consumed > MAX_ARCHIVE_BYTES:
            raise CheckError("Runtime image archive is too large to check")
        return data


def check_archive(host, container, path, expected):
    proc = subprocess.Popen(["docker", "-H", host, "cp", f"{container}:/opt/morde-cloud-runtime/{path}", "-"],
                            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, env={"PATH": os.environ.get("PATH", "")})
    actual = {}
    total = 0
    try:
        with tarfile.open(fileobj=BoundedPipe(proc.stdout), mode="r|") as archive:
            for member in archive:
                name = member.name.rstrip("/")
                if name.startswith("./"):
                    name = name[2:]
                if name != path and not name.startswith(path + "/"):
                    raise CheckError("Runtime image archive contains an unexpected path")
                if member.isdir():
                    continue
                if not member.isfile() or member.size > MAX_FILE_BYTES or name in actual:
                    raise CheckError("Runtime image contains an unsupported file")
                total += member.size
                if total > MAX_TOTAL_BYTES:
                    raise CheckError("Runtime image source is too large to check")
                content = archive.extractfile(member)
                if content is None:
                    raise CheckError("Runtime image source cannot be read")
                actual[name] = hashlib.sha256(content.read()).hexdigest()
        if proc.wait(timeout=60) != 0:
            raise CheckError("cannot read Runtime image source")
    finally:
        if proc.stdout:
            proc.stdout.close()
        if proc.poll() is None:
            proc.kill()
            proc.wait()
    wanted = {name: digest for name, digest in expected.items() if name == path or name.startswith(path + "/")}
    if not wanted or actual != wanted:
        raise CheckError(f"Runtime image {path} does not match candidate source")


def verify_service(unit, binary, config, env_file):
    def property_value(name):
        return subprocess.run(["systemctl", "show", unit, "-p", name, "--value"],
                              stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, check=True,
                              timeout=10, text=True, env={"PATH": os.environ.get("PATH", "")}).stdout.strip()
    if property_value("EnvironmentFiles") != f"{env_file} (ignore_errors=no)":
        raise CheckError("Portal service does not use exactly the checked environment file")
    if any(value.split("=", 1)[0] in ("CH_CLOUD_DSH_IMAGE", "CH_DOCKER_HOST")
           for value in shlex.split(property_value("UnsetEnvironment"))):
        raise CheckError("Portal service unsets the checked Runtime image")
    command = property_value("ExecStart")
    if command.count("argv[]=") != 1:
        raise CheckError("Portal service has an unsupported start command")
    args = command.split("argv[]=", 1)[1].split(" ;", 1)[0]
    if shlex.split(args) != [str(binary), "serve", "--config", str(config)]:
        raise CheckError("Portal service does not start the checked binary and config")


def verify(config, env_file, src):
    all_fields = config_fields(config)
    fields = all_fields["cloud_dsh"]
    enabled = fields.get("enabled", "true")
    if enabled not in ("true", "false"):
        raise CheckError("unsupported Cloud DSH enabled setting")
    if enabled == "false":
        return "Cloud DSH is disabled in the candidate deployment config"
    host = fields.get("docker_host", "")
    image = fields.get("image", "")
    if image == "${CH_CLOUD_DSH_IMAGE}":
        image = value_from_env(env_file, "CH_CLOUD_DSH_IMAGE")
    storage_host = all_fields["storage"].get("docker_host", "")
    if storage_host == "${CH_DOCKER_HOST}":
        storage_host = value_from_env(env_file, "CH_DOCKER_HOST")
    if not SOCKET.fullmatch(host) or not IMAGE.fullmatch(image):
        raise CheckError("Cloud DSH requires a local Unix socket and a fixed image digest")
    if not SOCKET.fullmatch(storage_host) or os.path.realpath(host[7:]) == os.path.realpath(storage_host[7:]):
        raise CheckError("Cloud DSH must use a Docker Engine separate from Host storage")
    if fields.get("script_path") != "/opt/morde-cloud-runtime/bin.mjs":
        raise CheckError("unsupported Cloud DSH Runtime script path")
    expected = source_files(src)
    try:
        info = json.loads(docker(["-H", host, "image", "inspect", image]).stdout)
    except (OSError, subprocess.SubprocessError, ValueError):
        raise CheckError("cannot inspect the fixed Runtime image on the configured DSH Docker Engine") from None
    if not isinstance(info, list) or len(info) != 1 or not isinstance(info[0], dict):
        raise CheckError("configured Runtime image inspection is invalid")
    image_info = info[0]
    image_config = image_info.get("Config")
    architecture = {"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}.get(platform.machine())
    if (not architecture or image_info.get("Os") != "linux" or image_info.get("Architecture") != architecture or
            not isinstance(image_config, dict) or image not in (image_info.get("RepoDigests") or []) or
            image_config.get("Volumes")):
        raise CheckError("configured Runtime image is not the expected local digest or declares volumes")
    image_env = image_config.get("Env") or []
    if not isinstance(image_env, list) or any(
            not isinstance(value, str) or (value != "PATH" and
            ("=" not in value or value.split("=", 1)[0] not in ("PATH", "LANG", "NODE_ENV"))) for value in image_env):
        raise CheckError("configured Runtime image declares an unsupported environment")
    container = ""
    try:
        container = docker(["-H", host, "create", "--pull=never", "--network=none", "--read-only",
                            "--label", "morde.deploy.image-check=true", "--entrypoint", "/bin/true", image]
                           ).stdout.decode("ascii").strip()
        if not CONTAINER_ID.fullmatch(container):
            raise CheckError("Docker returned an invalid temporary container identity")
        for path in ("src", *ROOT_FILES):
            check_archive(host, container, path, expected)
    finally:
        if CONTAINER_ID.fullmatch(container):
            try:
                docker(["-H", host, "rm", container])
            except (OSError, subprocess.SubprocessError):
                raise CheckError("could not remove the temporary Runtime image check container") from None
    return "Cloud DSH image matches candidate Runtime source"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config", required=True, type=pathlib.Path)
    parser.add_argument("--env", required=True, type=pathlib.Path)
    parser.add_argument("--src", required=True, type=pathlib.Path)
    parser.add_argument("--service", required=True)
    parser.add_argument("--binary", required=True, type=pathlib.Path)
    args = parser.parse_args()
    def terminate(_signal, _frame):
        raise SystemExit(1)
    signal.signal(signal.SIGTERM, terminate)
    try:
        verify_service(args.service, args.binary, args.config, args.env)
        print(verify(args.config, args.env, args.src))
    except CheckError as exc:
        print(f"Cloud DSH image check failed: {exc}", file=sys.stderr)
        return 1
    except (OSError, UnicodeError, ValueError, KeyError, TypeError, tarfile.TarError, subprocess.SubprocessError):
        print("Cloud DSH image check failed: could not inspect the configured service or local image", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
