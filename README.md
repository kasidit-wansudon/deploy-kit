# deploy-kit

`deploy` puts a git branch live on your servers over ssh and takes it back by itself when it is not healthy. For Laravel, Node.js and Go services that run directly on Linux machines, without containers.

- **Nothing changes until everything is built.** All servers build in parallel. If one build fails, no server is switched.
- **All or none.** After the switch every server is asked for its health. If one is not healthy, all of them go back to what they had, are restarted and checked again.
- **One deploy at a time.** The lock lives in the ssh connection: when `deploy` is killed, the lock goes with it.
- **Nothing to install on the server** except `git`, `tar` and what your build needs.

## Try it

This deploys a small page on your own machine, twice well and once broken. It needs Go 1.24 and git, no server:

```bash
git clone https://github.com/kasidit-wansudon/deploy-kit
cd deploy-kit
go run ./examples/demo
```

```
--- commit "Fatal error" and deploy
...
==> switching to 20261225_110115
==> failed: local: health check failed 4 times: status 500 instead of 200
==> rolling back
error: rolled back to the previous release: local: health check failed 4 times: status 500 instead of 200
visitors see: Hello again <!-- 20261225_110113 -->
```

## Use it

```bash
go install github.com/kasidit-wansudon/deploy-kit/cmd/deploy@latest
```

Write a `deploy.yaml`, for example from [laravel](examples/laravel.yaml), [nodejs](examples/nodejs.yaml) or [go](examples/go.yaml):

```yaml
project: my-app
releases_keep: 5

environments:
  production:
    servers:
      - { host: 203.0.113.10, user: deploy, ssh_key: ~/.ssh/deploy }
      - { host: 203.0.113.11, user: deploy, ssh_key: ~/.ssh/deploy }
    deploy_path: /var/www/my-app
    repo: git@github.com:org/my-app.git   # fetched by the server, with its own key
    branch: main
    shared: [.env, storage/]
    build_steps:
      - composer install --no-dev --optimize-autoloader
      - npm ci && npm run build
    run_once:
      - php artisan migrate --force
    after_switch:
      - sudo systemctl reload php8.4-fpm
    health_check:
      url: "http://{host}/up"
      expect_status: 200
      timeout: 30s
      retries: 5
    notify:
      slack_webhook: "${SLACK_WEBHOOK}"
```

| Command | |
|---|---|
| `deploy run [--env ENV] [--commit ID]` | Deploy the newest commit of the branch, or the given one, for example the one that CI has tested |
| `deploy rollback [--env ENV] [--to RELEASE]` | Make an earlier healthy release live, by default the one before |
| `deploy releases [--env ENV]` | List the releases on every server |
| `deploy status [--env ENV]` | Show what is live |
| `deploy config validate` | Check `deploy.yaml` without connecting |

`--env` may be left out when there is only one. `--config FILE` reads another file. `deploy run --rollback-on-fail=false` leaves a failed release live so that you can look at it; the default is to roll back. The exit status is 0, 1 for a failure or 2 for wrong usage.

ssh is the program you already have, so `~/.ssh/config`, agents, jump hosts and `known_hosts` work. It never asks questions: connect to a new server once by hand so that its key is known. `DEPLOY_SSH_COMMAND="ssh -F ./ssh_config"` replaces the command. `host: local` means this machine, without ssh.

## What happens

```
/var/www/my-app/
├── repo/                      git objects, so that later fetches are small
├── releases/20261225_100000/
├── releases/20261225_110000/
├── shared/.env, storage/      linked into every release
└── current -> releases/20261225_110000
```

1. Lock every server and read what is live.
2. Fetch. The first server decides on the commit, all others build the same one.
3. Unpack into a new release, link `shared`, run `build_steps` in it.
4. Run `run_once` on the first server.
5. Point `current` to the new release everywhere. This is one `rename`, there is no moment without a link. Then run `after_switch`.
6. Ask `health_check.url` up to `retries` times, spread over `timeout`.
7. Healthy: delete old releases, keep `releases_keep`. Not healthy, a failed `after_switch`, a lost connection or Ctrl-C: link back, run `after_switch` again, check again. If that fails too, the message starts with `ROLLBACK FAILED`. A server on which somebody else has moved `current` meanwhile is left alone.
8. Tell Slack or DingTalk (`dingtalk_webhook`, and `dingtalk_secret` for signed robots). A chat that does not answer never fails a deploy.

Settings worth knowing:

- **`shared`**: `storage/` with a slash is a directory and is created. A path without one is a file such as `.env`; it must be on the server before the first deploy. What the repository has at that path is copied to `shared/` the first time.
- **Steps** run with `sh -e` in the release directory and see `$RELEASE`, `$REVISION` and `$DEPLOY_PATH`. Each may take `step_timeout`, 15 minutes by default.
- **`expect_body: "{revision}"`** requires the commit in the answer. It catches the deploy that looks fine because the old process is still running. The commit is in the file `REVISION` of every release.
- **`{host}`** in the health check address asks each server itself instead of the load balancer. It is the `host` of `deploy.yaml`, and the question comes from the machine that runs `deploy`, so the port must be reachable from there.
- **`${NAME}`** in `notify` comes from the environment. Not set is an error, set but empty switches that chat off.

## Limits

- The switch of the link has no gap. Whether your service has one depends on `after_switch`: `php-fpm` reload and `pm2 reload` in cluster mode keep answering, `systemctl restart` does not.
- The new release gets real traffic while it is checked. There is no separate check before the switch.
- For a moment some servers run the new release and others the old one.
- A rollback does not touch the database. Write migrations that the old code can live with.
- After Ctrl-C or a timeout, a step may go on for a while on the server although ssh is gone.
- When a laptop falls asleep or the network breaks, the server is not told, and the lock stays until `sshd` gives up. With `ClientAliveInterval 15` in its configuration that takes a minute, by default it can take hours. The refused deploy says whose lock it is; `rm -r deploy.lock` in `deploy_path` frees it.
- nginx should pass `$realpath_root`, not `$document_root`, to php-fpm. Otherwise opcache may keep old files under the same path.
- Files marked `export-ignore` in `.gitattributes`, submodules and Git LFS content are not in the release.
- Runs on macOS and Linux. No Windows, no containers.

## Tests

```bash
go test -race ./...
```

They run the real shell scripts with real git. Several "servers" are directories behind a stand-in for `ssh`, which can also drop the connection at a bad moment; one test deploys through a real `sshd` on localhost and is skipped where `sshd` is missing. Slack and DingTalk are local fakes written from their public documentation: no message was sent to the real services. The tests were run on macOS, once more with `dash` and GNU coreutils in place of its own `sh` and tools, but not on a Linux machine. The Laravel, Node.js and Go files in `examples/` are checked for validity, not run against real servers.

## Related

[ci-pipeline-templates](https://github.com/kasidit-wansudon/ci-pipeline-templates) has a workflow that calls `deploy run`. [nginx-config-gen](https://github.com/kasidit-wansudon/nginx-config-gen) writes the web server configuration.

## License

MIT
