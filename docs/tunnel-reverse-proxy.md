# HTTPS トンネル向けリバースプロキシ設定ガイド

`db-branch` の HTTPS WebSocket トンネル（`GET /v1/branches/{name}/tunnels/{id}/connect`）を Nginx・Caddy・HAProxy・Traefik 等のリバースプロキシ配下で終端する場合の設定要点です。

## 必須要件

1. **バックエンド（`:7080`）との接続プロトコルに HTTP/1.1 を使う**
   `GET /v1/branches/{name}/tunnels/{id}/connect` は HTTP/1.1 の `Upgrade: websocket`（`101 Switching Protocols`）を要求します。プロキシのクライアント側が HTTP/2 や HTTP/3 でも、**リバースプロキシ ↔ `db-branch` (`:7080`) 間は HTTP/1.1** を指定してください（HTTP/2 へプロキシすると Upgrade が失敗し `426 upgrade_required` になります）。
2. **`Upgrade` と `Connection` ヘッダを転送する**
   ホップバイホップヘッダとして削除されないよう、`Upgrade: $http_upgrade` と `Connection: "upgrade"` を明示転送します。
3. **長期接続タイムアウトを確保する**
   プロキシの読み取り・書き込みアイドルタイムアウトをトンネルの `idle_timeout`（既定 `10m`）以上に設定してください。`db-branch` 自体は 15 秒間隔で `yamux` KeepAlive フレームを送出します。
4. **`trusted_proxies` と `public_url` の設定**
   クライアント IP の監査ログ記録や OAuth 2.1 `redirect_uri` / `resource` 検証のために、`config.toml`（`trusted_proxies`）および設定の `public_url` に公開 URL（例: `https://db.example.com`）を設定してください。WebSocket 自体は `X-Db-Branch-Forwarded` を外部から受け付けません。

---

## Nginx 設定例

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

upstream db_branch_backend {
    server 127.0.0.1:7080;
    keepalive 32;
}

server {
    listen 443 ssl http2;
    server_name db.example.com;

    ssl_certificate     /etc/ssl/certs/db.example.com.crt;
    ssl_certificate_key /etc/ssl/private/db.example.com.key;

    location / {
        proxy_pass https://db_branch_backend;
        proxy_http_version 1.1;

        proxy_set_header Host              $http_host;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto https;
        proxy_set_header Upgrade           $http_upgrade;
        proxy_set_header Connection        $connection_upgrade;

        # 長寿命トンネル向け（少なくとも idle_timeout 以上）
        proxy_read_timeout  1h;
        proxy_send_timeout  1h;
        proxy_buffering     off;
    }
}
```

## Caddy 設定例

Caddy v2 は標準で `Upgrade` を HTTP/1.1 バックエンドへ透過中継します。`transport http` のバックエンド側 TLS を設定し、`versions 1.1` で `:7080` と HTTP/1.1 で接続します。

```caddy
db.example.com {
    reverse_proxy https://127.0.0.1:7080 {
        transport http {
            versions 1.1
            tls
            tls_trusted_ca_certs /var/lib/db-branch/tls/cert.pem
        }
    }
}
```

## HAProxy 設定例

```haproxy
frontend https_in
    bind *:443 ssl crt /etc/haproxy/certs/db.example.com.pem alpn h2,http/1.1
    default_backend db_branch

backend db_branch
    mode http
    option http-buffer-request
    timeout tunnel 1h
    timeout server 1h
    # alpn http/1.1 でバックエンド :7080 と HTTP/1.1 Upgrade を維持
    server node1 127.0.0.1:7080 ssl verify required ca-file /var/lib/db-branch/tls/cert.pem alpn http/1.1
```

## `trusted_proxies` とクライアント IP 監査

リバースプロキシ（Nginx・Caddy・HAProxy 等）を経由すると、TCP の送信元 IP がプロキシ自身の IP（例: `127.0.0.1`）になります。`/etc/db-branch/config.toml` に信頼済みプロキシ CIDR を設定すると、`X-Forwarded-For` を**右端から左方向**へ信頼済みプロキシを取り除き、最初の非信頼 IP を実クライアント IP として監査ログ（`client_ip`）やレート制限に使用します。未設定または信頼外からの `X-Forwarded-For` は無視されるため、スプーフィングを防止できます。

```toml
[console]
trusted_proxies = ["127.0.0.1/32", "::1/128", "10.0.0.0/8"]
```

## PostgreSQL `SSLRequest` のローカル TLS 終端と `bind = "127.0.0.1"` 閉じ込み

- **PostgreSQL ローカル TLS 終端**: `db-branch tunnel` の `127.0.0.1` ローカルリスナーは、PostgreSQL クライアントの `SSLRequest` に対して手元のエフェメラル ECDSA 証明書で TLS を終端します（`psql sslmode=require` / `sslmode=prefer` がそのまま利用可能）。クライアント PC ↔ agent 間は TLS 1.3、ノード間は `:7070` mTLS で暗号化されており、DB プロセス直結はローカル通信のみとなります。
- **Zero Trust 閉じ込み（`bind = "127.0.0.1"`）**: 各ノードの `/etc/db-branch/config.toml` で `bind = "127.0.0.1"` を設定すると、DB サーバーが外部インターフェースへ待ち受けなくなり、`GET /v1/capabilities` の `direct_db_access` が `false` になります。Web コンソールは直接接続 DSN（ホスト/ポート/資格情報）の露出を抑え、`db-branch tunnel` 経由の接続のみを案内します。

## HTTP プロキシ経由でのクライアント接続

クライアント CLI（`db-branch tunnel`）は標準環境変数 `HTTPS_PROXY` / `HTTP_PROXY` / `NO_PROXY` を参照します（HTTP CONNECT トンネル経由で WebSocket over TLS 1.3 を張ります）。
