#!/usr/bin/env bash
# Runs on the server as the forced command of the CI deploy key (see deploy/README.md).
#
#   ssh healthtrack-deploy <commit-sha> < image.tar.gz
#
# It can do exactly one thing: load the image piped on stdin, move the checkout to that
# commit, restart HealthTrack's own containers, and roll back if the app does not become
# healthy. It never touches other projects or the shared Caddy proxy.
set -euo pipefail

DIR=/srv/healthtrack
LOCK=/tmp/healthtrack-deploy.lock
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }

sha="${SSH_ORIGINAL_COMMAND:-${1:-}}"
if [[ ! "$sha" =~ ^[0-9a-f]{40}$ ]]; then
	log "refused: expected a full 40-character commit sha, got '${sha:0:60}'"
	exit 2
fi

exec 9>"$LOCK"
flock -n 9 || { log "another deploy is running"; exit 3; }

cd "$DIR"
git fetch --quiet origin main
if ! git merge-base --is-ancestor "$sha" origin/main; then
	log "refused: $sha is not on origin/main"
	exit 2
fi

log "loading image for $sha"
loaded=$(gunzip | docker load | sed -n 's/^Loaded image: //p' | tail -1)
if [[ "$loaded" != "healthtrack:ci" ]]; then
	log "refused: stream contained '$loaded', expected healthtrack:ci"
	exit 2
fi
docker tag healthtrack:ci "healthtrack:$sha"

had_previous=0
if docker image inspect healthtrack:local >/dev/null 2>&1; then
	docker tag healthtrack:local healthtrack:previous
	had_previous=1
fi
prev_commit=$(git rev-parse HEAD)

git checkout --quiet --force --detach "$sha"
docker tag "healthtrack:$sha" healthtrack:local

cd deploy
log "starting containers"
docker compose up -d --no-build --remove-orphans
# Prometheus reads its rules from a bind mount; a reload picks up changed files.
docker compose kill -s SIGHUP healthtrack-prometheus >/dev/null 2>&1 || true

healthy() { [[ "$(docker inspect -f '{{.State.Health.Status}}' "$(docker compose ps -q healthtrack-app)" 2>/dev/null)" == healthy ]]; }
for _ in $(seq 1 30); do
	if healthy; then
		log "app healthy on $sha"
		# keep the three newest commit tags, drop older ones
		docker images healthtrack --format '{{.Tag}} {{.CreatedAt}}' | grep -E '^[0-9a-f]{40} ' |
			sort -k2 -r | tail -n +4 | awk '{print $1}' | xargs -r -I{} docker rmi -f "healthtrack:{}" >/dev/null 2>&1 || true
		exit 0
	fi
	sleep 3
done

log "app did not become healthy; rolling back"
docker compose logs --tail 40 healthtrack-app || true
cd "$DIR"
git checkout --quiet --force --detach "$prev_commit"
if [[ $had_previous == 1 ]]; then
	docker tag healthtrack:previous healthtrack:local
	(cd deploy && docker compose up -d --no-build --remove-orphans)
	log "rolled back to previous image and commit $prev_commit"
fi
exit 1
