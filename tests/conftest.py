from __future__ import annotations

import subprocess
import time
from pathlib import Path

import docker
import pytest
import urllib3

from tests.helpers.cluster import ClusterManager
from tests.helpers.lifecycle import start_new_cluster
from tests.helpers.mock_api import MockApiClient

urllib3.disable_warnings(urllib3.exceptions.InsecureRequestWarning)


@pytest.hookimpl(hookwrapper=True)
def pytest_runtest_makereport(item, call):
    outcome = yield
    report = outcome.get_result()
    manager = item.funcargs.get("cluster")
    if report.when != "call" or not report.failed or manager is None:
        return
    # Preserve failure evidence before fixtures remove disposable containers.
    for name in manager._all_node_names():
        try:
            result = manager._container(name).exec_run([
                "sh", "-c",
                "tail -n 18 /var/log/supervisor/etcd.out.log; "
                "tail -n 18 /var/log/supervisor/updater.out.log; "
                "tail -n 18 /var/log/supervisor/patroni.err.log",
            ])
            report.sections.append((name + " agent diagnostics", result.output.decode(errors="replace")))
        except Exception as exc:
            report.sections.append((name + " diagnostics unavailable", str(exc)))


def pytest_addoption(parser):
    parser.addoption("--skip-image-build", action="store_true", help="Reuse images already built from the current runtime source")
    parser.addoption("--postgres-major", choices=("14", "15", "18"), default="14", help="PostgreSQL image variant to build and exercise")
    parser.addoption("--upgrade-from-image", help="Pre-update safety-enabled image for the optional rolling package-upgrade test")
    parser.addoption("--legacy-from-image", help="Pre-safety auto-bootstrap image for the optional legacy-volume rollout tests")


@pytest.fixture(scope="session")
def docker_client():
    return docker.from_env()


@pytest.fixture(scope="session")
def project_dir() -> Path:
    return Path(__file__).parent.parent.resolve()


@pytest.fixture(scope="session")
def compose_cmd(request) -> list[str]:
    command = ["docker", "compose", "-f", "docker-compose.yml", "-f", "docker-compose.test.yml"]
    major = request.config.getoption("--postgres-major")
    if major != "14":
        command += ["-f", f"docker-compose.pg{major}-smoke.yml"]
    return command


@pytest.fixture(scope="session")
def pg_password(project_dir: Path) -> str:
    env_file = project_dir / ".env"
    for line in env_file.read_text().splitlines():
        if line.startswith("POSTGRES_SUPERUSER_PASSWORD="):
            return line.split("=", 1)[1].strip()
    raise RuntimeError("POSTGRES_SUPERUSER_PASSWORD not found in .env")


@pytest.fixture(scope="session")
def built_image(project_dir: Path, compose_cmd: list[str], request):
    if not request.config.getoption("--skip-image-build"):
        subprocess.run(compose_cmd + ["build"], cwd=project_dir, check=True)
    return True


@pytest.fixture(scope="module")
def running_cluster(project_dir: Path, compose_cmd: list[str], built_image):
    subprocess.run(compose_cmd + ["down", "-v", "--remove-orphans"], cwd=project_dir, check=False)
    time.sleep(10)  # Wait for Docker to fully release networks/volumes before starting
    start_new_cluster(project_dir, compose_cmd)
    yield
    subprocess.run(compose_cmd + ["down", "-v", "--remove-orphans"], cwd=project_dir, check=False)
    time.sleep(10)  # Wait for Docker to fully clean up before next module starts


@pytest.fixture(scope="module")
def cluster(running_cluster, docker_client):
    manager = ClusterManager(docker_client)
    manager.wait_for_healthy(timeout=480)
    yield manager
    manager.cleanup_dynamic()


@pytest.fixture(scope="module")
def mock_api(running_cluster):
    return MockApiClient("http://172.20.0.5:80")


@pytest.fixture(scope="function", autouse=True)
def reset_mock_api(mock_api: MockApiClient):
    mock_api.reset()
    yield
