"""Lose the sole seed before either empty placement has cloned PostgreSQL."""

import json
import subprocess
import time

import pytest

from tests.helpers.cluster import BASE_NODES, EXTRA_NODES, ClusterManager
from tests.helpers.mock_api import MockApiClient


@pytest.fixture(scope="module")
def running_cluster(project_dir, compose_cmd, built_image, docker_client, tmp_path_factory):
    override = tmp_path_factory.mktemp("primary-removal") / "compose.json"
    override.write_text(json.dumps({"services": {
        name: {"environment": {
            "AUTO_BOOTSTRAP_IF_FRESH": "true",
            "ALLOW_NEW_CLUSTER_BOOTSTRAP": "false",
            "EXPECTED_POSTGRES_SYSTEM_ID": "",
            "BOOTSTRAP_PEER_CONFIRM_CYCLES": "2",
            # Node 3 reaches the new seed through the delayed identity relay.
            "HOST_PROXY_PORT": "15433" if name == "postgres-node3" else "5433",
        }} for name in BASE_NODES
    }}))
    command = compose_cmd + ["-f", str(override)]
    manager = ClusterManager(docker_client)
    try:
        subprocess.run(command + ["down", "-v", "--remove-orphans"], cwd=project_dir, check=True)
        subprocess.run(command + ["up", "-d", "--no-build"], cwd=project_dir, check=True)
        wait_for(MockApiClient().health, "the placement API")
        yield manager
    finally:
        manager.cleanup_dynamic()
        subprocess.run(command + ["down", "-v", "--remove-orphans"], cwd=project_dir, check=True)


@pytest.fixture
def cluster(running_cluster):
    # This scenario deliberately begins before any replicas are ready.
    return running_cluster


def wait_for(check, description, timeout=120):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if check():
            return
        time.sleep(1)
    raise AssertionError(f"Timed out waiting for {description}")


def hold_join(container, *, stop_updater=False):
    # Keep the actual identity responder and topology updater running while
    # preventing a learner from registering before the primary disappears.
    wait_for(lambda: container.exec_run(["supervisorctl", "status", "etcd"]).exit_code == 0,
             "etcd supervisor startup")
    # The updater may otherwise restart etcd when it discovers the new seed.
    services = ["updater", "etcd"] if stop_updater else ["etcd"]
    result = container.exec_run(["supervisorctl", "stop", *services])
    assert result.exit_code == 0, result.output


# Relay the original nonce, headers and signed body without knowing any keys.
# The primary is allowed four seconds to produce its local database proof.
DELAY_JOIN = """
import http.client
import http.server
import json
import pathlib
import time

class Relay(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        upstream = http.client.HTTPConnection('127.0.0.1', 5433, timeout=5)
        upstream.request('GET', self.path, headers=dict(self.headers))
        response = upstream.getresponse()
        body = response.read()
        if (self.headers.get('X-Flux-Join-Probe') == '1' and response.status == 200
                and json.loads(body).get('join')):
            time.sleep(2.2)
            pathlib.Path('/tmp/delayed-join').touch()
        self.send_response(response.status)
        self.send_header('X-Flux-Identity-Signature', response.getheader('X-Flux-Identity-Signature', ''))
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)
        upstream.close()

http.server.ThreadingHTTPServer(('0.0.0.0', 15433), Relay).serve_forever()
"""


def test_unpinned_placements_replace_departed_seed_and_join_with_slow_proof(cluster, mock_api):
    old, candidate, follower = "postgres-node1", "postgres-node2", "postgres-node3"
    old_name = "node-" + BASE_NODES[old].ip.replace(".", "-")
    new = "test-node4"
    seed = cluster._container(candidate)
    replica = cluster._container(follower)
    hold_join(seed)
    hold_join(replica)
    cluster.wait_for_healthy(expected_members=1, timeout=180)
    old_id = cluster.get_pg_system_id(old)
    assert old_id and cluster.get_leader() == old_name
    assert len(cluster.etcd_cmd(old, "member", "list").splitlines()) == 1
    cluster.exec_sql("CREATE TABLE old_primary_only (id integer)")

    # Fence the only writer. Keep its stopped container and volume offline.
    cluster.kill_node(old)
    survivors = [BASE_NODES[name].ip for name in (candidate, follower)]
    mock_api.set_nodes(survivors)
    for container in (seed, replica):
        result = container.exec_run(["supervisorctl", "start", "etcd"])
        assert result.exit_code == 0, result.output
    def incomplete_placement_is_stable():
        return all(c.exec_run(["grep", "-q", "desired IPs (2).*stable=true",
                               "/var/log/supervisor/updater.out.log"]).exit_code == 0
                   for c in (seed, replica))

    wait_for(incomplete_placement_is_stable, "both nodes to observe stable incomplete placement")
    for container in (seed, replica):
        result = container.exec_run(["sh", "-ec",
            "test ! -e /var/lib/postgresql/data/global/pg_control; "
            "test ! -e /var/lib/etcd/member; "
            f"grep '^ETCD_INITIAL_CLUSTER=.*{old_name}=' /etc/cluster_env"])
        assert result.exit_code == 0, result.output

    # Keep the replacement's etcd offline until the delayed join succeeds so
    # node 3 cannot obtain an alternate proof from a faster peer.
    seed.exec_run(["python3", "-c", DELAY_JOIN], detach=True)
    mock_api.set_nodes(survivors + [EXTRA_NODES[new].ip])
    cluster.spawn_fresh_node(new, base_env_from=candidate)
    replacement = cluster._container(new)
    hold_join(replacement, stop_updater=True)
    cluster.wait_for_healthy(expected_members=2, timeout=300)
    assert seed.exec_run(["test", "-f", "/tmp/delayed-join"]).exit_code == 0
    new_id = cluster.get_pg_system_id(candidate)
    assert new_id and new_id != old_id
    learned = replica.exec_run(["cat", "/var/lib/etcd/.flux-pg-identity.json"])
    assert learned.exit_code == 0, learned.output
    assert json.loads(learned.output)["system_id"] == new_id
    assert cluster.exec_sql("SELECT to_regclass('public.old_primary_only')") == [(None,)]

    result = replacement.exec_run(["supervisorctl", "start", "updater", "etcd"])
    assert result.exit_code == 0, result.output
    cluster.wait_for_healthy(expected_members=3, timeout=180)
    assert all(cluster.get_pg_system_id(name) == new_id for name in (candidate, follower, new))
    members = cluster.etcd_cmd(candidate, "member", "list").splitlines()
    assert len(members) == 3
    assert all(old_name not in line for line in members)
    cluster.exec_sql("CREATE TABLE after_replacement (id integer)")
    cluster.exec_sql("INSERT INTO after_replacement VALUES (1)")
    assert cluster.exec_sql("SELECT id FROM after_replacement") == [(1,)]
