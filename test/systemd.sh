#!/bin/sh
# Installs pgstash on this machine and lets systemd take backups of a PostgreSQL
# container. It changes the machine, so it runs only on a CI runner.
set -eux
[ "${CI:-}" = true ]
cd "$(dirname "$0")/.."

./build.sh v0.0.1
(cd dist && python3 -m http.server 8099 --bind 127.0.0.1 >/dev/null 2>&1) &
web=$!
trap 'kill $web; docker rm -f -v pgstash-it-pg pgstash-it-s3 >/dev/null 2>&1' EXIT
sleep 1

install() { cat install.sh | sudo env PGSTASH_URL=http://127.0.0.1:8099 sh; }
install
[ "$(pgstash version)" = "pgstash v0.0.1" ]
[ "$(sudo stat -c %a /etc/pgstash/config.toml)" = 600 ]

mkdir -p dist/s3
echo '{"identities":[{"name":"it","credentials":[{"accessKey":"it","secretKey":"it-secret"}],"actions":["Admin"]}]}' >dist/s3/s3.json
docker run -d --name pgstash-it-s3 -p 127.0.0.1:8333:8333 -v "$PWD/dist/s3:/conf:ro" chrislusf/seaweedfs:latest server -dir=/data -s3 -s3.config=/conf/s3.json
docker run -d --name pgstash-it-pg -e POSTGRES_PASSWORD=it-password postgres:18 -c summarize_wal=on
for _ in $(seq 60); do
	docker exec pgstash-it-pg sh -c "PGPASSWORD=it-password psql -h 127.0.0.1 -U postgres -c 'select 1'" && break
	sleep 1
done
docker exec pgstash-it-pg psql -U postgres -c "create role pgstash login replication password 'it-password'"
docker exec pgstash-it-pg sh -c 'echo "host replication pgstash 127.0.0.1/32 scram-sha-256" >> "$PGDATA/pg_hba.conf"'
docker exec pgstash-it-pg psql -U postgres -c "select pg_reload_conf()"

pub=$(pgstash keygen dist/key.txt)
echo it-secret | sudo tee /etc/pgstash/secret >/dev/null
echo '*:*:*:pgstash:it-password' | sudo tee /etc/pgstash/pgpass >/dev/null
sudo chmod 600 /etc/pgstash/secret /etc/pgstash/pgpass
sudo tee /etc/pgstash/config.toml >/dev/null <<END
spool_dir = "/var/lib/pgstash"
[storage]
endpoint = "http://127.0.0.1:8333"
bucket = "pgstash-it"
path_style = true
access_key_id = "it"
secret_access_key_file = "/etc/pgstash/secret"
[encryption]
public_keys = ["$pub"]
[[server]]
name = "production"
docker_container = "pgstash-it-pg"
user = "pgstash"
password_file = "/etc/pgstash/pgpass"
checkpoint = "fast"
night = "00:00"
night_hours = 24
END
for _ in $(seq 60); do
	echo 's3.bucket.create -name pgstash-it' | docker exec -i pgstash-it-s3 weed shell && break
	sleep 1
done

install # an upgrade keeps the configuration
sudo grep -q pgstash-it-pg /etc/pgstash/config.toml

if sudo pgstash status; then exit 1; fi # no backup yet
sudo pgstash schedule on
systemd-analyze verify /etc/systemd/system/pgstash.service /etc/systemd/system/pgstash.timer
systemctl list-timers pgstash.timer | grep pgstash.service
sudo systemctl start pgstash.service || { sudo journalctl -u pgstash.service --no-pager; exit 1; }
sudo journalctl -u pgstash.service --no-pager | tail -30
sudo pgstash status
sudo pgstash list production | grep full
sudo env "PATH=$PATH" pgstash restore production --key dist/key.txt --to /var/tmp/restored --docker-image postgres:18 --min-free-gb 1
command -v tmux || sudo apt-get install -y tmux
sudo env CI=true test/ui.sh production dist/key.txt
sudo pgstash schedule off
[ ! -e /etc/systemd/system/pgstash.timer ]
sudo pgstash status | grep "timer is off"
