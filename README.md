# deploy-kit

Zero-downtime deployment CLI for Go, Laravel, and Node.js services. Pull → build → atomic swap → health-check → notify. One-command deploys with automatic rollback.

[![Go Version](https://img.shields.io/badge/Go-1.21+-blue)](https://golang.org)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

## Features

- Pull from Git + build (composer, npm, go build)
- Atomic release swap via symlink
- Health-check polling before traffic switch
- Automatic rollback on health-check failure
- Keep N previous releases for fast rollback
- Slack / DingTalk deploy notifications
- Parallel deploys across multiple servers

## Installation

```bash
go install github.com/kasidit-wansudon/deploy-kit/cmd/deploy@latest
```

## Quick Start

```bash
# Deploy to production
deploy run --env production

# Deploy with rollback on failure
deploy run --env production --rollback-on-fail

# Rollback to previous release
deploy rollback --env production

# List releases
deploy releases --env production
```

## Configuration

```yaml
# deploy.yaml
project: my-laravel-app
releases_keep: 5

environments:
  production:
    servers:
      - host: "203.0.113.10"
        user: "deploy"
        ssh_key: "~/.ssh/id_rsa"
    deploy_path: "/var/www/my-app"
    repo: "git@github.com:org/my-app.git"
    branch: "main"
    build_steps:
      - "composer install --no-dev --optimize-autoloader"
      - "php artisan migrate --force"
      - "php artisan config:cache"
      - "npm ci && npm run build"
    health_check:
      url: "https://my-app.com/health"
      expect_status: 200
      timeout: 30s
      retries: 5
    notify:
      slack_webhook: "${SLACK_WEBHOOK}"
      dingtalk_webhook: "${DINGTALK_WEBHOOK}"
```

## Release Directory Layout

```
/var/www/my-app/
├── releases/
│   ├── 20260411_100000/    # previous
│   ├── 20260411_120000/    # current (symlinked)
│   └── 20260411_130000/    # new (being deployed)
├── shared/
│   ├── .env
│   └── storage/            # shared across releases
└── current -> releases/20260411_120000/  # symlink
```

## Deploy Flow

```
1. git clone/pull → new release dir
2. run build steps
3. link shared files (.env, storage)
4. run post-build steps (migrate, cache)
5. atomic: current symlink → new release
6. health-check poll (30s timeout)
7. success → notify + cleanup old releases
   failure → rollback symlink + notify
```

## API Reference (CLI)

| Command | Description |
|---------|-------------|
| `deploy run [--env ENV]` | Deploy latest code |
| `deploy rollback [--env ENV] [--to RELEASE]` | Rollback |
| `deploy releases [--env ENV]` | List all releases |
| `deploy status [--env ENV]` | Current release info |
| `deploy config validate` | Validate deploy.yaml |

## Project Structure

```
deploy-kit/
├── cmd/deploy/main.go
├── deployer/
│   ├── deployer.go
│   ├── git.go
│   ├── builder.go
│   ├── swapper.go
│   ├── healthcheck.go
│   └── rollback.go
├── notifier/
│   ├── slack.go
│   └── dingtalk.go
└── examples/
    ├── laravel.yaml
    └── nodejs.yaml
```

## Related Projects

- [ci-pipeline-templates](https://github.com/kasidit-wansudon/ci-pipeline-templates)
- [nginx-config-gen](https://github.com/kasidit-wansudon/nginx-config-gen)
- [oak-cli](https://github.com/kasidit-wansudon/oak-cli)

## License

MIT
