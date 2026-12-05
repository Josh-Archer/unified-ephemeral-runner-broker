"""Stage a pinned, read-only GitHub runner into a Tiny invocation's scratch."""
import shutil
from pathlib import Path

_VERSION_FILE = ".uecb-runner-version"
_LAUNCHER_FILES = ("config.sh", "env.sh", "run.sh", "run-helper.sh.template")
_NEEDED_BIN_FILES = ("Runner.Listener", "Runner.Listener.dll", "Runner.Worker", "Runner.Worker.dll")


def prepare_immutable_runner(source, destination, expected_version):
    source = Path(source).resolve(strict=True)
    destination = Path(destination)
    # These are installed at image build; no download or clone fallback.
    if (source / _VERSION_FILE).read_text(encoding="ascii").strip() != expected_version:
        raise ValueError("Immutable runner version mismatch")
    if source in destination.resolve().parents or destination.exists():
        raise ValueError("Immutable runner requires a fresh separate work directory")
    bin_source = source / "bin"
    externals = source / "externals"
    if not externals.is_dir() or externals.is_symlink() or bin_source.is_symlink():
        raise ValueError("Immutable runner layout is incomplete")
    for stem in _LAUNCHER_FILES + tuple(f"bin/{name}" for name in _NEEDED_BIN_FILES):
        path = source / stem
        if not path.is_file() or path.is_symlink():
            raise ValueError(f"Immutable runner layout missing {stem}")
    destination.mkdir(mode=0o700)
    try:
        out_bin = destination / "bin"
        out_bin.mkdir(mode=0o700)
        for name in _LAUNCHER_FILES:
            shutil.copy2(source / name, destination / name)
        for item in bin_source.iterdir():
            output = out_bin / item.name
            if item.name.startswith("Runner."):
                if not item.is_file() or item.is_symlink():
                    raise ValueError("Unexpected immutable Runner component")
                shutil.copy2(item, output)
            else:
                resolved = item.resolve(strict=True)
                if source not in resolved.parents:
                    raise ValueError("Immutable runner entry resolves outside image layout")
                output.symlink_to(resolved, target_is_directory=resolved.is_dir())
        (destination / "externals").symlink_to(externals, target_is_directory=True)
        (destination / "_work").mkdir(mode=0o700)
    except BaseException:
        shutil.rmtree(destination)
        raise
    return destination
