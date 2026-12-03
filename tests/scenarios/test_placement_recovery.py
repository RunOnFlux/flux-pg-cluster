"""Recovery from one surviving placement after a mixed-version rollout."""

import json
import subprocess
import time

import psycopg2
import pytest
import requests

from tests.helpers.cluster import BASE_NODES, EXTRA_NODES
from tests.helpers.lifecycle import start_new_cluster
from tests.scenarios.test_package_upgrade import upgrade_images


COHORT = "/var/lib/etcd/.flux-placement-cohort.json"
RETIRED = "/var/lib/postgresql/data/.flux-agent/placement-retired"


@pytest.fixture(scope="module")
def rolling_spec(project_dir, compose_cmd, upgrade_images):
    old_id, _ = upgrade_images
    override = project_dir / ".pytest_cache" / "placement-rollout.json"
    override.parent.mkdir(exist_ok=True)
    spec = {"services": {name: {
        "image": old_id,
        "environment": {"FLUX_PLACEMENT_RECOVERY": "true"},
    } for name in BASE_NODES}}
    override.write_text(json.dumps(spec))
    return override, spec


@pytest.fixture(scope="module")
def running_cluster(project_dir, compose_cmd, built_image, rolling_spec):
    override, _ = rolling_spec
    previous = compose_cmd[:]
    compose_cmd[:] = previous + ["-f", str(override)]
    try:
        subprocess.run(compose_cmd + ["down", "-v", "--remove-orphans"], cwd=project_dir, check=True)
        start_new_cluster(project_dir, compose_cmd)
        yield
    finally:
        subprocess.run(compose_cmd + ["down", "-v", "--remove-orphans"], cwd=project_dir, check=True)
        compose_cmd[:] = previous


def wait_until(check, description, timeout=180):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if check():
            return
        time.sleep(2)
    pytest.fail(description)


def client_view(mock_api, ip, ips):
    path = f"{mock_api.base_url}/admin/client-nodes/{ip}"
    if ips is None:
        requests.delete(path, timeout=10).raise_for_status()
    else:
        requests.put(path, json={"nodes": [{"ip": entry} for entry in ips]}, timeout=10).raise_for_status()


def test_rollout_then_automatic_majority_replacement(cluster, mock_api, project_dir, compose_cmd,
                                                      upgrade_images, rolling_spec, pg_password, request):
    _, new_image = upgrade_images
    override, spec = rolling_spec
    names = list(BASE_NODES)
    initial_ips = [BASE_NODES[name].ip for name in names]
    system_id = cluster.get_pg_system_id(names[0])
    cluster.exec_sql("CREATE TABLE placement_sentinel (value text)")
    cluster.exec_sql("INSERT INTO placement_sentinel VALUES ('retained')")

    for i, name in enumerate(names):
        spec["services"][name]["image"] = new_image
        override.write_text(json.dumps(spec))
        subprocess.run(compose_cmd + ["up", "-d", "--no-deps", "--no-build",
                                      "--force-recreate", name], cwd=project_dir, check=True)
        cluster.wait_for_healthy(timeout=240)
        assert cluster.get_pg_system_id(name) == system_id
        assert cluster.exec_sql("SELECT value FROM placement_sentinel") == [("retained",)]
        if i < len(names) - 1:
            assert cluster._container(names[0]).exec_run(["test", "!", "-e", COHORT]).exit_code == 0
        if i == 0:
            # One API reader has only a partial location list during the rollout.
            client_view(mock_api, initial_ips[0], initial_ips[:2])
            first_start = cluster._container(names[0]).attrs["State"]["StartedAt"]

    assert cluster._container(names[0]).attrs["State"]["StartedAt"] == first_start
    client_view(mock_api, initial_ips[0], None)
    wait_until(lambda: cluster._container(names[0]).exec_run(["test", "-s", COHORT]).exit_code == 0,
               "survivor did not record the fully upgraded voting membership")

    # Retire the current primary so both sessions can write before delisting.
    # Keep the same sessions open to detect stale pooled connections.
    leader = cluster.get_leader()
    primary = next(name for name in names if "node-" + BASE_NODES[name].ip.replace(".", "-") == leader)
    primary_ip = BASE_NODES[primary].ip
    survivor_name = next(name for name in names if name != primary)
    former_names = [name for name in names if name != survivor_name]
    former_ip = BASE_NODES[next(name for name in former_names if name != primary)].ip
    wait_until(lambda: cluster._container(survivor_name).exec_run(["test", "-s", COHORT]).exit_code == 0,
               "selected survivor did not record the fully upgraded voting membership")
    sessions = []
    for port in (5432, 5433):
        conn = psycopg2.connect(host=primary_ip, port=port, dbname="postgres", user="postgres",
                                password=pg_password, connect_timeout=5, sslmode="require",
                                options="-c statement_timeout=5000")
        request.addfinalizer(conn.close)
        conn.autocommit = True
        sessions.append(conn)
        with conn.cursor() as cur:
            cur.execute("UPDATE placement_sentinel SET value = value")
            assert cur.rowcount == 1

    replacements = list(EXTRA_NODES)
    fresh_ips = [EXTRA_NODES[name].ip for name in replacements]
    current = [BASE_NODES[survivor_name].ip, *fresh_ips]
    mock_api.set_nodes(current)
    # The first replacement temporarily sees a complete but conflicting API view.
    client_view(mock_api, fresh_ips[0], [current[0], former_ip, fresh_ips[0]])

    def former_members_fenced():
        for name in former_names:
            container = cluster._container(name)
            container.reload()
            if container.status == "running":
                # With restart enabled, the fenced container can be running
                # with only the placement guard and no PostgreSQL or etcd.
                checks = container.exec_run(["sh", "-ec",
                    f"test -s {RETIRED}; "
                    "! netstat -lnt | grep -Eq '[:.](5432|2379)[[:space:]]'"])
                if checks.exit_code != 0:
                    return False
            elif container.status not in {"exited", "restarting"}:
                return False
        return True

    wait_until(former_members_fenced, "removed placements retained service eligibility")
    for conn in sessions:
        with pytest.raises(psycopg2.OperationalError):
            with conn.cursor() as cur:
                cur.execute("UPDATE placement_sentinel SET value = 'old writer'")
        assert conn.closed, "delisting left an established PostgreSQL session open"
    print("Delisting closed both established write sessions before starting replacements.", flush=True)

    # Do not let new learners join while the old quorum is still available.
    # This forces the actual two-voter loss rather than ordinary replacement.
    for name in replacements:
        cluster.spawn_fresh_node(name, unset_env=("EXPECTED_POSTGRES_SYSTEM_ID",))
    survivor = cluster._container(survivor_name)
    wait_until(lambda: b"lacks matching placement" in survivor.exec_run(
        ["tail", "-n", "150", "/var/log/supervisor/updater.err.log"]).output,
        "expected the conflicting Flux view to block majority recovery")
    for name in replacements:
        assert cluster._container(name).exec_run(
            ["test", "!", "-e", "/var/lib/postgresql/data/global/pg_control"]).exit_code == 0

    print("Both old voters fenced and the conflicting placement view blocked recovery.", flush=True)
    client_view(mock_api, fresh_ips[0], None)
    # A previously fenced volume must not resume even if that node sees an old view.
    client_view(mock_api, former_ip, initial_ips)
    for name in former_names:
        cluster._container(name).restart(timeout=10)
    wait_until(former_members_fenced, "former placement restarted PostgreSQL or etcd")
    # Exclude original nodes from the readiness count. They no longer own votes.
    cluster.wait_for_healthy(timeout=300)
    for name in [survivor_name, *replacements]:
        assert cluster.get_pg_system_id(name) == system_id

    # A PostgreSQL status snapshot can predate voter promotion.
    def all_voters():
        try:
            members = cluster.etcd_cmd(survivor_name, "member", "list", retries=1).splitlines()
        except RuntimeError:
            return False
        return len(members) == 3 and all(line.endswith(", false") for line in members) and all(
            any(f"https://{ip}:2380" in line for line in members) for ip in current)
    wait_until(all_voters, "recovery did not rebuild the three-member voting cluster")
    assert cluster.exec_sql("SELECT value FROM placement_sentinel") == [("retained",)]
    print("Recovered three voters, the original PostgreSQL system ID, and the sentinel.", flush=True)
