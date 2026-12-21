"""Restore a dump written by the backup agent into a separate PostgreSQL instance."""

from tests.helpers.cluster import BASE_NODES


def test_primary_backup_restores_data_and_roles(cluster):
    cluster.exec_sql("CREATE ROLE backup_test_reader")
    cluster.exec_sql("CREATE TABLE backup_sentinel (value text)")
    cluster.exec_sql("INSERT INTO backup_sentinel VALUES ('restored')")
    cluster.exec_sql("GRANT SELECT ON backup_sentinel TO backup_test_reader")

    leader = cluster.get_leader()
    assert leader is not None
    primary = next(name for name, cfg in BASE_NODES.items() if leader == f"node-{cfg.ip.replace('.', '-')}")
    result = cluster._container(primary).exec_run(["bash", "-c", r"""
        set -euo pipefail
        bin="/usr/lib/postgresql/$POSTGRES_MAJOR/bin"
        work=$(mktemp -d)
        BACKUP_ENABLED=true BACKUP_DIR="$work/dumps" /app/flux-agent backup &
        backup_pid=$!
        cleanup() {
            kill "$backup_pid" 2>/dev/null || true
            if [ -f "$work/restore/postmaster.pid" ]; then
                "$bin/pg_ctl" -D "$work/restore" -m immediate -w stop
            fi
        }
        trap cleanup EXIT

        shopt -s nullglob
        for ((attempt=0; attempt<30; attempt++)); do
            dumps=("$work/dumps/"*.sql.gz)
            if [ "${#dumps[@]}" -gt 0 ]; then
                break
            fi
            sleep 1
        done
        test "${#dumps[@]}" -eq 1
        gzip -t "${dumps[0]}"

        "$bin/initdb" -D "$work/restore" -U restore_admin --auth-local=trust --auth-host=reject >/dev/null
        "$bin/pg_ctl" -D "$work/restore" -l "$work/postgres.log" \
            -o "-k $work -c listen_addresses=''" -w start
        restore=("$bin/psql" -X -h "$work" -p 5432 -U restore_admin -v ON_ERROR_STOP=1)
        gzip -dc "${dumps[0]}" | "${restore[@]}" -d postgres -q
        "${restore[@]}" -d postgres -At <<'SQL'
SET ROLE backup_test_reader;
SELECT value FROM backup_sentinel;
SQL
    """], user="postgres")

    output = result.output.decode()
    assert result.exit_code == 0, output
    assert "restored" in output.splitlines(), output
