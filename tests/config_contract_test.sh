#!/bin/sh
set -eu

repo_dir=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
config_dir="$repo_dir/nginx/conf.d"
legacy_config="$config_dir/registry.istoreos.com.conf"
caddy_config="$config_dir/registry.istoreos.com.caddy"
nginx_config="$config_dir/registry-backend.nginx"
reverse_dropin="$repo_dir/systemd/kspeeder-reverse.service.d/manifest-proxies.conf"

test -f "$legacy_config"
test -f "$caddy_config"
test -f "$nginx_config"
test -f "$reverse_dropin"

grep -Fq 'listen 443 ssl http2;' "$legacy_config"
grep -Fq 'include ssl/cf_any_istoreos.com/cf_any_istoreos.com.nginx.conf;' "$legacy_config"
grep -Fq 'reverse_proxy 127.0.0.1:9080' "$caddy_config"
grep -Fq 'output file /var/log/caddy/registry.istoreos.com.log' "$caddy_config"

grep -Fq 'listen 127.0.0.1:9080;' "$nginx_config"
grep -Fq 'proxy_pass http://127.0.0.1:5000;' "$nginx_config"
grep -Fq 'proxy_pass http://127.0.0.1:8082/split/;' "$nginx_config"
grep -Fq 'proxy_cache_use_stale error timeout updating http_429' "$nginx_config"
grep -Fq 'EnvironmentFile=/etc/kspeeder/revalidate-proxies.env' "$reverse_dropin"
grep -Fq 'ExecStart=/opt/workspace/docker-registry-proxy-runtime/reverse' "$reverse_dropin"

if command -v caddy >/dev/null 2>&1; then
	caddy adapt --config "$caddy_config" --adapter caddyfile >/dev/null
fi

echo 'config contract: ok'
