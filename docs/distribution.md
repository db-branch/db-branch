# 配布（APT リポジトリ）

## 利用者の手順

```sh
curl -fsSL https://apt.db-branch.com/db-branch.gpg | sudo tee /usr/share/keyrings/db-branch.gpg >/dev/null
echo "deb [signed-by=/usr/share/keyrings/db-branch.gpg] https://apt.db-branch.com stable main" | sudo tee /etc/apt/sources.list.d/db-branch.list
sudo apt update
sudo apt install db-branch          # Recommends で db-branch-proxysql と proxysql も入る
sudo db-branch init --pool <pool>
```

### アップグレード（`apt upgrade`）

新しい版が出たら、`apt` で更新できる。クラスタ構成ではフォロワーから 1 台ずつ、リーダーを最後にして実行する（詳細は [updates.md](updates.md)）。

```sh
sudo apt update
sudo apt upgrade                    # db-branch と導入済みの db-branch-* モジュールが一緒に上がる
```

更新中（`prerm upgrade`）は `db-branch.service` を止めず、`postinst` で再起動します（有効化済みなら `restart`、事前に `systemctl disable` / `mask` で無効化している場合は再有効化せず稼働中のみ `try-restart` し、`/etc/db-branch/config.toml` がなくても失敗しません）。稼働中のデータベースインスタンス（`db-branch-mysqld@*`・`db-branch-postgres@*`・`db-branch-rt@*`）は停止しません。`db-branch-proxysql` の更新時は `db-branch.service` のみ `try-restart` します。

モジュールも一緒に上がった場合は、全ノードを更新したあとに `db-branch module install <モジュール名>`（または `--version <新しい版>`。最新候補と一致していれば省略可。例: `db-branch module install proxysql`）でクラスタの記録を最新の版へ揃える（[modules.md](modules.md)）。エージェントは記録より新しいモジュールを勝手にダウングレードしない。

### 削除・完全削除（`apt remove` / `apt purge`）

- **`sudo apt remove db-branch`**: エージェント（`db-branch.service`）のみを停止します。データ保護のため、稼働中のデータベースインスタンス（`db-branch-mysqld@*`・`db-branch-postgres@*`・`db-branch-rt@*`）、`/var/lib/db-branch`、ZFS データセット、および設定（`/etc/db-branch`）は残ります。
- **`sudo apt purge db-branch`**: 設定ファイルとパッケージ由来の設定状態（`/etc/db-branch` 配下および `/etc/modprobe.d/db-branch-zfs.conf`）を削除します。`/var/lib/db-branch`、ZFS データセット、および稼働中 DB のデータは削除しません。

## リポジトリの中身

| パッケージ | 中身 |
|---|---|
| `db-branch`（amd64 / arm64） | agent・CLI・Web コンソール。`Recommends: db-branch-proxysql` |
| `db-branch-proxysql`（amd64 / arm64） | ProxySQL を設定するモジュール（`/usr/lib/db-branch/modules/proxysql`）。`proxysql (= 3.0.12)` に依存し、入れると agent を再起動して読み込ませる |
| `proxysql`（amd64 / arm64） | 公式リリースの .deb をそのまま転載（SHA-256 は `packaging/proxysql/upstream.env`） |
| `proxysql-3.0.12.tar.gz` | ProxySQL のソース（GPL-3.0 のため、バイナリと同じ場所で提供する） |

- 構成: `dists/stable/{InRelease,Release,Release.gpg}`、`dists/stable/main/binary-{amd64,arm64}/Packages`、`pool/main/...`、公開鍵 `db-branch.asc` / `db-branch.gpg`
- 作り方: `make deb deb-proxysql && make apt-repo APT_KEY=<鍵の指紋>`（`scripts/fetch-proxysql.sh` が ProxySQL を取得して SHA-256 を確認し、`scripts/apt-repo.sh` が `apt-ftparchive` で索引を作って署名する）
- CI（`.github/workflows/release.yml`）: `v*` のタグを push すると、両アーキテクチャの .deb（`make deb-oss`: `db-branch` と `db-branch-proxysql`。マスカーの各モジュールは別リポジトリで配布）を作り、`release` 環境の `publish` ジョブが次を行う。タイマーでの定期実行はない。
  1. タグが main の履歴にあることを確かめる
  2. 署名鍵を取り込み、`packaging/apt-signing-key.fpr` に書いた指紋と同じ鍵か確かめる（違えば止まる）
  3. `make apt-repo` で今回リリースする `.deb`（および ProxySQL）を `dist/apt/pool/` に配置し、今回分の索引と公開鍵を作る
  4. `scripts/publish-apt.py --key "$APT_KEY"` で R2 に上げる。`pool/` の新しいファイル（1 年の immutable）と公開鍵を先に上げたあと、CDN キャッシュを通さず R2 から直接 `Packages` を読み直して今回のパッケージをマージ（同一 `Package` / `Version` / `Architecture` の重複除去および提供終了パッケージ除外）・`Release` / `Release.gpg` / `InRelease` 署名を行い、アップロード直前にも R2 上の `Packages` が変わっていないか確認する。`Packages*` → `Release` → `Release.gpg` → `InRelease` の順で上げたあと（60 秒キャッシュ）、R2 から直接読み直して（直後と一定時間後の 2 回）自分の版と他パッケージの最新版が残っていること・署名とハッシュが整合していることを検証し、欠けていれば最大 5 回（間にゆらぎ付き待機）読み直しからやり直す（上限到達時は失敗終了）
  5. 公開されたリポジトリに、利用者と同じ手順で `apt-get update` と `download` をして確かめる
  6. 続いて `deb-release` ジョブが GitHub Release へ `.deb`（`db-branch` / `db-branch-proxysql`、amd64/arm64）と `SHA256SUMS` / `SHA256SUMS.asc` を添付する（`v1` 以降等で `client-release` も走る場合は `deb-release` の後に実行し、`SHA256SUMS` に `.deb` とクライアント書庫の両方を含めて署名・更新する）

## 公開先と設定

- 公開先は Cloudflare R2 のバケット `db-branch-apt`（カスタムドメイン `apt.db-branch.com`）。索引（`dists/`、公開鍵）は Cloudflare のキャッシュルールで 60 秒に抑えてある（抑えないと、リリース直後に古い索引が返り、`Hash Sum mismatch` になる）。
- GitHub の `release` 環境（`v*` のタグからだけ読める）に、次の Secrets を置く。
  - `APT_SIGNING_KEY`: 署名用の秘密鍵（`gpg --armor --export-secret-keys <指紋>` の出力）
  - `APT_SIGNING_PASSPHRASE`: その鍵のパスフレーズ
  - `CLOUDFLARE_API_TOKEN`: R2 の編集だけを許す API トークン
  - `CLOUDFLARE_ACCOUNT_ID`: Cloudflare のアカウント ID
- 本番の署名鍵を作ったら、指紋を `packaging/apt-signing-key.fpr` に書いて commit する。ジョブは、この指紋と違う鍵では署名しない。
- 必須レビュアーによる承認は、GitHub の有料プラン、またはリポジトリの公開で使える。それまでは、`release` 環境を `v*` のタグだけに絞っている。
- ブランチ保護とルールセットのひな形は `.github/rulesets/`、設定をまとめて入れるスクリプトは `scripts/apply-github-settings.sh`。private のあいだは GitHub が断るので、公開したあとにもう一度実行する。

## 署名鍵の扱い

- 秘密鍵は、パスフレーズ付きでパスワード管理ツールなどに保管し、失効証明書も別に保管する。リポジトリや開発用の VM には置かない。
- 鍵を替えるときは、新しい鍵で署名した索引を出し、公開鍵（`db-branch.gpg`）を差し替える。利用者は鍵を入れ直す。
- 秘密鍵が漏れたら、失効証明書を使って失効させ、新しい鍵で出し直す。

## 検証（2026-11-10）

使い捨ての鍵で署名したリポジトリを node1 から HTTP で配り、node3 で `apt update`（署名の検証）→ `apt install db-branch` を実行し、db-branch の更新と db-branch-proxysql の追加、`proxysql` の取得がリポジトリから行われることを確認した。試験用の設定は削除済み。
