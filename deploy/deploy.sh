#!/bin/sh
# Deploys one environment on the server: fast-forwards its checkout to the
# branch and rebuilds/restarts its compose stack, then fails if the bot isn't up.
#
#   staging     ~/dj_sanya_staging  develop
#   production  ~/dj_sanya_go       main
#
# GitHub Actions runs it over SSH with a key that can do nothing else: the key's
# authorized_keys line is `command="$HOME/bin/sanya-deploy",restrict`, and the
# environment name arrives in SSH_ORIGINAL_COMMAND. Install or update it on the
# server with: install -m 755 deploy/deploy.sh ~/bin/sanya-deploy
#
# ponytail: installed as a copy outside the checkouts, so a deploy never rewrites
# the script it is running; re-run the install line when this file changes.
set -eu

main() {
	case "${SSH_ORIGINAL_COMMAND:-${1:-}}" in
	staging) dir="$HOME/dj_sanya_staging" branch=develop ;;
	production) dir="$HOME/dj_sanya_go" branch=main ;;
	*)
		echo "usage: sanya-deploy staging|production" >&2
		exit 2
		;;
	esac

	# One deploy per environment at a time; a second push waits for the first.
	exec 9>"/tmp/sanya-deploy-$branch.lock"
	flock 9

	cd "$dir"
	git fetch -q origin "$branch"
	git checkout -q "$branch"
	# Fails instead of clobbering if someone committed on the server.
	git merge -q --ff-only "origin/$branch"
	git submodule update -q --init --recursive
	echo "deploying $branch at $(git log --oneline -1)"
	docker compose up -d --build --remove-orphans

	# The bot exits on fatal startup errors (bad token, ...) and Docker restarts
	# it in a loop, so check it stays up for a while instead of trusting `up`.
	sleep 30
	bot="$(docker compose ps -q dj_sanya_go)"
	state="$(docker inspect -f '{{.State.Running}} {{.RestartCount}}' "$bot")"
	docker logs --tail 15 "$bot" 2>&1 | grep -iv token || true
	if [ "$state" != "true 0" ]; then
		echo "bot is not healthy after deploy (running, restarts: $state)" >&2
		exit 1
	fi
	echo "deployed $branch: bot running"
}

main "$@"
