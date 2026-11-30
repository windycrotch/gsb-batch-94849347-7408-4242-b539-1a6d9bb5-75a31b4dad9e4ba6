"""Run the tuner navigation regression against a disposable production server."""
import importlib.util
from pathlib import Path
import subprocess
import tempfile

scripts = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("compat", scripts / "test-patch-compatibility.py")
compat = importlib.util.module_from_spec(spec)
spec.loader.exec_module(compat)

with tempfile.TemporaryDirectory(prefix="antennarr-tuner-ui-") as tmp:
    root = Path(tmp)
    binary = root / "antennarr"
    subprocess.run(["go", "build", "-o", str(binary), "./cmd/antennarr"], cwd=scripts.parent, check=True)
    app = compat.Installation(root / "data")
    with app.running(binary):
        subprocess.run(["node", str(scripts / "test-tuner-loading.mjs"), app.admin], check=True)
