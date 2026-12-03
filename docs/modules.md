# 拡張モジュールの作り方

有償モジュール（`auth`・`audit` など）や独自の拡張は、db-branch 本体を変えずに別のバイナリとして追加する。1.0 の公開互換契約は `pkg/ext`（ポート）と `pkg/ext/proto/runtime/v1`（外部ランタイムモジュール向け gRPC プロトコル）であり、`pkg/ext/plugin`（`net/rpc`）は内部向け・非推奨扱い。

## ポート

| ポート | 呼ばれるとき | OSS の既定 |
|---|---|---|
| `ext.Authenticator` | コンソールのログイン（ユーザー名とパスワード）、API の `Authorization: Bearer <token>` | `admin` およびコアコンソールユーザー（`user:<email>`）のパスワード認証と API トークン（個人用・サービス用） |
| `ext.Authorizer` | すべての API 呼び出しの前（`branch.create`、`branch.read`、`base.delete` などのアクション名と対象） | ログインしていれば許可 |
| `ext.AuditSink` | 変更を伴う呼び出し・拒否・ログインの後 | agent の構造化ログに 1 行 |
| `ext.Router` | 振り分けの設定（ブランチごとの hostgroup・ユーザー・コメントの規則）が変わったとき | なし（振り分けをしない）。`db-branch-proxysql` モジュールが ProxySQL を設定する |

- 認証は「モジュール → admin パスワード」の順に試す。扱わない資格情報には `ext.ErrUnauthenticated` を返す
- 認可は全モジュールが許可したときだけ通る。拒否は `ext.ErrForbidden` を包んだエラー
- 監査は全モジュールに届く。既定では失敗しても API は止めず、agent のログに残す（設定 `audit.fail_closed` で、記録できない変更を拒否できる）
- 振り分けは最初に見つかった Router だけを使う（ノードあたりプロキシは 1 つ）。`Module.Ports`（`mysql`・`postgres`）が接続先 URL のポートになる
- ノード間で転送された要求は、最初に受けたノードで認可・監査し、転送先では元の利用者として認可だけを行う（二重に記録しない）
- ローカルソケット（root と db-branch-admin グループ）からの呼び出しの利用者は `local`

アクション名の一覧は `internal/interface/httpapi/server.go` の `routes`。

## 書き方

```go
package main

import (
	"github.com/db-branch/db-branch/pkg/ext"
	"github.com/db-branch/db-branch/pkg/ext/plugin"
)

func main() {
	plugin.Serve(ext.Module{Name: "audit-file", Version: "0.1.0", AuditSink: mySink{}})
}
```

例: `examples/module-audit-file`（監査イベントを JSON Lines で書き出す）、`cmd/db-branch-proxysql`（ProxySQL を設定する Router）。

## クラスタ全体への導入（2026-11-10）

- `db-branch module install <名前>`（またはコンソールの Settings → Modules → Enable）で、パッケージ `db-branch-<名前>` を全ノードに入れる。版は実行したノードで apt が入れられる最新版（`--version` で指定可）を Raft に記録し、全ノードがその版に揃える。後から参加したノードにも入る
- **一覧に表示するモジュールの絞り込み（`modules.listed`）**: コンソールおよび `GET /v1/modules` の `available` には、既定で `audit,auth,history,proxysql` だけを載せる。設定 `modules.listed`（カンマ区切り、`*` で APT リポジトリにある全モジュール、空にすると既定値に復元）を Settings 画面または `db-branch settings set core modules.listed=...` で変えられる。すでにクラスタへ記録・導入されているモジュール（有効・無効・削除中）は一覧外でも `items` とコンソールにそのまま表示され、`db-branch module install <名前>` / `POST /v1/modules` も一覧外の名前をそのまま受け付ける（ライセンス検証も APT 上の全モジュールを見る）。既定 4 つ以外のモジュールが表示されるときは、`GET /v1/modules` で `items[].beta: true` と `beta_available` が付き、コンソールでは名前の横に「Beta / ベータ」バッジ、CLI `db-branch module list` では `(beta)` が表示される
- 各ノードの agent は記録と手元を 30 秒ごと（記録が変わったときはすぐ）に照合し、`apt-get install/remove` を `systemd-run` の一時ユニットで実行する（パッケージの postinst が agent を再起動するため、apt を agent の子プロセスにしない）。エージェント内の `apt-get`（`install`・`remove`・`upgrade`・`update`）はすべて直列化し、同時に複数の `apt-get` を走らせない（外部の `apt` / `dpkg` ロックも `DPkg::Lock::Timeout=60` で待つ）
- **導入済みが記録より新しい場合（ダウングレードしない）**: `apt upgrade` などでコアと一緒にモジュールが新しい版へ上がったとき、手元の版がクラスターの記録より新しければダウングレードは行わない。1 台だけ先に上げた途中状態で他ノードへ旧コア非対応の版を強制したり、W-18 のローリング更新（キャンセル後の状態を含む）や Raft の互換性を壊したりしないためである。警告ログ、`module.version_ahead` イベント（SSE `/v1/events` および通知）、`GET /v1/modules` の `problem`、`dbbranch_module_problem` メトリクスで知らせる。全ノードを上げ終えたあと、`db-branch module install <名前>`（または `--version <版>`）でクラスターの記録を揃えると解消する
- **失敗時の指数バックオフと観測**: パッケージのインストール・削除が失敗したときは指数バックオフ（1 分 → 2 分 → 4 分 → …、上限 30 分）で間隔を延ばし、クラスターのモジュール記録が変わったときだけ即座にリセットする。連続して失敗する（2 回以上）と、`module.sync_failed` イベント（SSE・通知）、`GET /v1/modules` の `problem`、`dbbranch_module_problem` メトリクスに表れる（復旧すると消える）
- `db-branch module remove <名前>`（Disable）で全ノードから削除する
- 削除済みの記録を一覧から消すには `db-branch module forget <名前>`（API: `POST /v1/modules/{name}/forget`、アクション名 `module.forget`、Raft プロトコル 22）
- 記録されたモジュールを読み込めていないノードは、コンソールと API の操作を `503 modules_pending` で断る（認証・認可のモジュールが一部のノードにだけない状態を作らないため）。状態の確認・ログイン・モジュールと設定の操作・ローカルソケットからの操作は通す
- 以前から手で入れていたモジュールのパッケージは、起動時にクラスタのものとして記録する
- 各ノードに db-branch の APT リポジトリが設定されていること（docs/distribution.md）

## 設定

- モジュールは `Module.Settings`（項目の定義：キー・表示名・説明・型 string/int/bool/duration・既定値）と `Configurable` を持てる。値はクラスタで 1 つ（Raft）で、コンソールの Settings 画面に項目が出る。起動時と変更時に全ノードのモジュールへ `Configure` で渡る
- proxysql モジュールの設定: コメントによる振り分けの有効・無効、クライアントに見せる MySQL の版
- proxysql モジュールの画面（コンソールのナビの「ProxySQL」）: 全ノードの ProxySQL を 1 画面で見る読み取り専用の表示。ノード数・クエリ/秒・クライアント接続・遅いクエリ、ノード別の状態、ブランチ別（削除済みのブランチは「削除済み（hostgroup N）」と灰色で出し、落ちたサーバーの数に入れない。サーバー数・最悪の状態・接続の使用/空き/エラー・クエリ数・コメント規則の一致数）、負荷の大きい文の上位 10 件（振り分け設定にないブランチの文は「削除済み（hostgroup N）」と出す。ProxySQL は再起動までその統計を残す）を 5 秒ごとに更新する。モジュールの API は `GET /v1/ext/proxysql/stats`（このノード。`?node=` で他ノード）と `GET /v1/ext/proxysql/cluster?nodes=a,b`（全ノードを集めて合計）で、`ext.proxysql.read` で認可する（読み取り権限のない利用者には見えない。上位の文はリテラルを `?` にした形だが、テーブル名・列名は全ブランチ分が見えるので、この権限は運用者に限ること。読み取りは監査しない）。今後、値の入った全文（実行中のクエリなど）を出す機能を足すときは、`ext.proxysql.read` とは別の権限（例: `ext.proxysql.read_sql`）で守り、この権限では見せない。`nodes` は重複を除き 64 ノードまで。値は ProxySQL の管理インターフェースの `stats_*` 表から読み、設定は変えない。Raft の状態は増やさず、クエリ/秒は前回との差から出す。PostgreSQL 側の統計が読めないときは、MySQL 側だけを表示して理由を画面に出す

## 配置

- バイナリを `/usr/lib/db-branch/modules/` に置き、agent を再起動する。root 所有で、グループやその他が書き換えられないこと（シンボリックリンク・親ディレクトリ権限・setuid も検証し、満たさなければ読み込まない）。子プロセスにはホスト環境変数を渡さない（`SkipHostEnv`）
- agent は起動時にディレクトリ内の実行ファイルを名前順に起動し、ハンドシェイク（`plugin.Handshake`）に応えたものだけを使う
- 読み込んだモジュールは `GET /v1/capabilities` の `modules` に出る
- 従来の拡張モジュールの通信は `hashicorp/go-plugin` の net/rpc（内部向け・非推奨扱い）、外部ランタイムモジュールは `pkg/ext/proto/runtime/v1` の gRPC を用いる（[runtime-modules-standard.md](runtime-modules-standard.md)）

## 実行ユーザーと権限の宣言

モジュールは agent（root）の子として起動する。root が要らないモジュールまで root で動かすと、管理者が書いた入力（マスクのルール、ポリシーの SQL など）を扱うモジュールの 1 つの欠陥が、ノードの root に届く。そこで、モジュールが必要な権限を宣言し、agent はそのとおりに起動する。

| `privilege` | 起動するアカウント | 向いているモジュール |
|---|---|---|
| `root` | agent と同じ root | ファイルシステムのマウント、ZFS、root 所有の資格情報のファイルを持つもの。**誰に何を許すかを決めるもの**(認可・ポリシー)と、**他のモジュールが書き換えられては困る記録**(監査のジャーナル)も、ここに置く(下の注) |
| `service` | データベースのサービスユーザー `db-branch`(補助グループなし。`db-branch-admin` を含まない) | データベースのソケットやブランチのデータに触れるもの(マスカー、diff、history)。DB サーバーと同じ権限で、管理者が書いた入力を外部ツールに渡しても root には届かない |
| `isolated` | モジュールごとの専用アカウント `db-branch-mod-<バイナリ名>`(補助グループなし。何も所有しない) | agent との RPC、ネットワーク、自分の DataDir だけで足りるもの(例: SSO の認証) |

> **注: `service` に認可や認証を置かない。** `db-branch` は DB サーバーのアカウントで、ブランチのログインから(SQL の外へ出る欠陥を通じて)届きうる(SECURITY.md の範囲)。そのアカウントで動くモジュールは、ソケットの差し替えや ptrace で乗っ取られうる。認可・ポリシー・監査を決めるモジュールが `service` だと、DB サーバーの欠陥が「誰でも許可」に変わる。そこで **agent は、`service` で起動するモジュールが次のポートを持つと、起動せずに理由つきで失敗させる**: `Authenticator`・`PrincipalResolver`・`Authorizer`・`AuditSink`・`BranchPolicy`(延長・TTL の上限を含む)・`MaskPolicy`・`Storage`。これらは `root` か `isolated` に置く。

### 宣言の形

宣言は 2 か所にあり、役目が違う。

1. **マニフェスト `<バイナリ名>.module.json`**(バイナリと同じディレクトリ。パッケージが置く)。**agent はこれを見て、起動前にアカウントを決める**。root 所有・グループとその他が書き込めない・シンボリックリンクでない・4 KiB 以下。

   ```json
   {"privilege": "service"}
   ```

   未知のフィールド、`root`・`service`・`isolated` 以外の値、壊れた JSON は、そのモジュールを**起動しない**(root に落とさない)。

2. **ハンドシェイクの `ext.Module.Privilege`**(`plugin.Serve` に渡す)。モジュールが自分で申告する最小の権限。起動後に `Info.Privilege` として届く。agent はマニフェストと照合する。
   - マニフェストが、モジュールの申告より低い(序列は `root` > `service` > `isolated`): モジュールを止めて、理由つきで読み込みに失敗させる(`module needs root ... starts it as "service"`)。
   - マニフェストが、申告より高い: 起動し、ログに「申告より多い権限で動いている」と出す。

起動前に決める必要があるので、ハンドシェイクだけでは足りない(起動した後には、すでにモジュールのコードが root で動いている)。マニフェストが決め、ハンドシェイクが、それでは足りないモジュールを見つける。

### 宣言のない古いモジュール

マニフェストのないモジュールは、これまでどおり root で起動し、起動のたびにログへ警告を出す(`module has no privilege manifest, so it runs as root`)。パッケージが `<バイナリ名>.module.json` を同梱すれば消える。この互換は次のメジャー版で外し、宣言のないモジュールを読み込まなくする予定。

### root 以外で動くモジュールの環境

- `service` は、パッケージが作る `db-branch` で起動する。`isolated` の `db-branch-mod-<バイナリ名>` は、最初にそのモジュールを起動するときに agent が作る(`--system`、ホームなし、`nologin`。既存のアカウントのホームやシェルが安全でなければ起動しない)。パッケージのインストールではアカウントを作らない。バイナリ名は小文字・数字・`-` で 18 文字まで(Linux のユーザー名の上限 32 文字に収めるため)。
- バイナリは、他のユーザーから読めて実行できること(`0755`)。そうでなければ、理由つきで失敗する。
- **モジュールの名前(`ext.Module.Name`)は、バイナリ名と同じにする**(`service`・`isolated` のとき。違えば、起動せずに失敗する)。DataDir とアカウントは、root が置いたバイナリ名から決まる。モジュールが自分で名乗った名前で決まると、別のモジュール(たとえば root の `audit`)の DataDir を、自分の持ち物に付け替えさせられる。名前は、どの権限でも、ディレクトリ名にできるもの(`/` や制御文字を含まない、`.`・`..` でない)で、**ほかのモジュールと重ならない**こと(重なる 2 つ目は起動しない)。
- アカウントを作れない・使えない(root と同じ uid など)ときは、root で起動せず、そのモジュールの読み込みを失敗にする。
- 環境変数は `PATH` だけ、作業ディレクトリは `/`。agent の補助グループ(`db-branch-admin` など)は持たない。agent のソケットや `/etc/db-branch` には届かない。
- DataDir(`/var/lib/db-branch/modules/<モジュール名>`、`0700`)は、agent が起動のたびに、モジュールが動くアカウントの持ち物にそろえる。root・service・isolated を行き来しても、中身の所有者がついてくる。**付け替えは、モジュールのプロセスを起動する前に行う**(`service` のモジュールは DB サーバーと同じ uid なので、動いている間は付け替えと競合しうる)。走査は、開いているディレクトリからの相対(`openat` と `O_NOFOLLOW`)だけで行い、リンクやソケットは辿らず付け替えもせず、最上位を先に付け替えて `0700` で締め出す。深さは 64 段まで。ほかの名前でも指されているファイル(ハードリンク)、別のファイルシステムへ出るディレクトリは、拒否する。付け替えに失敗したモジュールは起動しない。親の `modules` は、各アカウントが自分のディレクトリまで辿れるよう `0755`。
- `service` のモジュールの DataDir は `db-branch` の持ち物になり、DB サーバー(同じアカウント)から読める。秘密を置かない。`isolated` にはその心配がない。
- **残る範囲**: `service` のモジュールとの通信(go-plugin のソケット)は、そのモジュールが `/tmp` に作る。同じアカウントの別のプロセス(DB サーバーを乗っ取った者)は、ソケットを差し替えて、agent に偽の応答を返せる。信頼を決めるポートを `service` に置かせないのはこのためで、それ以外のポート(マスクの実行、サーバーオプション、画面)への偽の応答が届く範囲は、DB のアカウントがすでに触れるデータの範囲に収まる。

### このリポジトリと有償モジュールの宣言

| モジュール | privilege | 理由 |
|---|---|---|
| `proxysql`(core 同梱) | `root` | 管理用の資格情報のファイルが `/var/lib/db-branch/proxysql/admin.json`(root 所有)にある。ルーティングを変えられる資格情報を、DB のアカウントに渡さない。DataDir へ移せば `isolated` にできる |
| `audit` | `root` | ジャーナルの改ざん検知(ハッシュの連鎖)を、DB のアカウントと他のモジュールから守る |
| `auth` | `isolated` | RPC と IdP への HTTPS だけ。認証を決めるので `service` にはしない |
| `history` | `service` | ブランチのデータとソケットに触れる |

有償モジュールの宣言は、それぞれのリポジトリの変更で行う。

## 未実装

- ProxySQL の接続記録を AuditSink に流す処理
- 宣言のないモジュールの読み込み拒否(次のメジャー版)

## モジュールの API・画面・クラスタ共通データ（プロトコル 9）

- **API:** `ext.Module.Handler` を持つモジュールは `/v1/ext/<モジュール>/...` で自前の API を出せる。GET は `ext.<モジュール>.read`、それ以外は `ext.<モジュール>.write` として認可し、書き込みは監査する。`?node=<ノード>` を付けると、そのノードのモジュールが答える（ノードごとのファイルを読むときなど）
- **画面:** `Pages` に挙げたページ（HTML、スクリプトとスタイルは別ファイル）は、コンソールのナビに並び、枠の中に表示される（`/m/<モジュール><パス>`）。書き込みには `GET /v1/auth/session` の `csrf_token` を `X-CSRF-Token` に付ける
- **クラスタ共通データ:** `Starter.Start` で受け取る `Host.Store` に、ユーザーや方針などの小さな記録を置ける（Raft で全ノードに複製。キー 256 バイト・値 64 KiB・1 モジュール 1 万件・8 MiB まで）。ログのような大量のデータは `Host.DataDir`（ノードごと）に置く
- **ライセンス:** 有償モジュールは `Configure` で受け取る `ext.LicenseKey` を `pkg/ext/license` で確かめる。エラーを返すとコンソールのモジュール欄に表示される

## ブランチの操作・サーバー設定・復元後の処理（history モジュール向け）

ブランチの変更を記録し、任意の時点へ戻す有償モジュール `history`（`db-branch-modules` の `docs/history.md`）のために足した拡張ポイント。どれも既存のモジュールには影響しない（追加のみ。古いモジュールは何も変わらず動き、新しいモジュールが古い agent で動くときは `Host.Branches` が nil になる）。

| 拡張点 | 内容 |
|---|---|
| `ext.ServerOptioner`（`Module.ServerOptioner`） | ブランチのサーバーの設定ファイルに行を足す。`ServerOptions(ctx, ServerBranch) (ServerOptions{Config []string}, error)`。agent がブランチのサーバー設定を書くたび（作成・再作成・再起動・復元）に呼ぶ。MySQL は `my.cnf` の `[mysqld]` に足す。PostgreSQL は未対応（無視） |
| `ext.RestoreFinisher`（`Module.RestoreFinisher`） | 復元（チェックポイントの復元・リセット）の直後、サーバーが**保守モード**（`skip-networking`。誰も接続できない）で動いている間に呼ぶ。`AfterRestore(ctx, ServerBranch, note)`。モジュールが復元を頼んだときに渡した `note` がある復元でだけ呼ぶ。中断後はやり直すので、冪等に書く。失敗しても復元は戻さない（チェックポイントのデータのまま起動し、agent のログに残る） |
| `ext.Host.Branches`（`ext.BranchHost`） | この**ノードの**ブランチを扱う口: `Branch` / `Branches` / `Graph`（チェックポイントと線の構造）/ `CreateCheckpoint` / `RestoreCheckpoint(name, checkpoint, note)`（完了まで待つ。`@reset` は作成時の状態。どちらも今の状態を自動では保存しない（モジュールが必要なら、先に `CreateCheckpoint` で取る））/ `DB`（管理者としてサーバーに入る口: ソケットとクライアントツール）/ `OpenLine`・`CloseLine`（ある線、またはあるチェックポイント（`@reset` は作成時の状態）の時点のデータを**読み取り専用**でマウント）/ `StartOperation`・`ReportOperation`・`EndOperation`（モジュールの操作をコンソールや `GET /v1/operations/{id}` に出す。1 時間で閉じなければ失敗） |
| `/v1/ext/<モジュール>/branches/<名前>/...` | この形のパスは、そのブランチを持つノードのモジュールに自動で転送される（`?node=` を付けなくてよい） |

- `ServerBranch` はブランチ名・所有者・エンジンと版・`Record`（このブランチは記録する）・`Creating`・`Anonymous`（ログインなしで作られたブランチ。記録しない）・`Maintenance`。作成時にエラーを返すと作成が失敗する（`ErrForbidden` を包めば拒否として 403）
- **記録するかどうかは、ブランチを作るときに一度だけ決まり、あとから変わらない**。決まり方は 2 つ。作成の要求が `record: true` を持つか、持たないブランチについて agent が作成の直前に一度だけ `ServerOptions` を `Creating: true`（`Record` は false）で呼び、モジュールが返す `ServerOptions.Record` が true か（history モジュールの `record_all` がオンのときの答え）。決まった値はブランチの `Record` として保存し、それ以降の呼び出しでは `Record` だけを見る。モジュールは `Record` のブランチにだけ記録の設定を返し、自分の設定（`record_all`）を後から見直してはならない。`Creating` はそれ以外の呼び出しでは false
- 記録するブランチ（`Record`）は、起動のたびに（作成・作り直し・リセット・チェックポイントの復元・履歴の復元・agent やノードの再起動）モジュールのオプションが付かなければ**起動しない**。モジュールが無い、止めてある、ライセンスが無い、いずれでも同じ。作成と作り直しとリセットは失敗にして理由を `status_reason` に出す。再起動で起動できなかったブランチも `failed` と理由にし、モジュールが戻ったあとの次の起動で `ready` に戻る。記録しないブランチには、`record_all` がオンになっていても記録のオプションは付かない
- ストアは、既存のブランチを書き換えるとき `Record` を保存済みの値のまま変えない（`PutBranch`）。API・CLI・コンソールに記録を切り替える手段は無い。Raft のコマンドの意味は変わらない（プロトコルは 15 のまま）
- `POST /v1/branches` の `record: true` は `ServerOptioner` が受け付けたときだけ通る。`GET /v1/capabilities` の `record` が true のとき、コンソールは作成画面にだけチェックボックスを出す（作ったあとは「Recording: on / off」と表示するだけ）
- `GET /v1/branches/{name}/checkpoints` は `lines`（線の構造: 番号・現在の線か・親の線・元のチェックポイント）、`live`、`head` を足して返す。コンソールのグラフはこれで描く
- ライセンス: `license.FeatureHistory`（`history`）。どのプランに入れるかは `pkg/ext/license` の `planFeatures` の 1 か所

## 自分のモジュールを他のノードで呼ぶ

2 つのブランチのデータとスキーマを比べる有償モジュール `diff`（提供終了）のために足した拡張点。追加のみ。互換のため残している。古い agent では `Host.API` が nil になる。

| 拡張点 | 内容 |
|---|---|
| `ext.Host.API`（`ext.ModuleAPI`） | `Call(ctx, ext.Request) (ext.Response, error)`。モジュールが**自分自身の API**（`Handler`）を、クライアントが呼ぶのと同じ経路で呼ぶ。`/branches/<名前>/...` のパスはそのブランチを持つノードのモジュールが、`RawQuery` に `node=<ノード>` を付ければそのノードのモジュールが答える。モジュールが `Request.Principal` に渡した利用者として `ext.<モジュール>.read`（GET）・`.write`（それ以外）を認可し、書き込みは監査する |
| `ext.BranchState.Base` / `Snapshot` | ブランチの作成元のベースとスナップショット |

- 用途: ブランチ A のノードで動くモジュールが、別のノードにあるブランチ B の中身（チェックサムや行）を、B のノードのモジュールに頼む。データベースの認証情報はノードの外に出ない（各ノードのモジュールがローカルのソケットで自分のブランチだけを読み、結果だけが agent 間の相互 TLS を通る）
- `Principal` は呼び出し元のモジュールが責任を持つ（モジュールは agent と同じ信頼の内側で動く）。受けた要求の利用者をそのまま渡すこと
- ライセンス（masking・diff）: `license.FeatureMasking`・`license.FeatureDiff` の定数は互換のため残すが、モジュールが提供終了のため、どのプランの説明にも載せない（どのプランにも入らない）。Lite は `history` で 3 ノードまで、Team は `roles`・`teams`・`history` で 5 ノードまで（無制限のコンソールユーザー自体は OSS コア標準）、Business は `roles`・`teams`・`audit`・`sso`・`history` で 10 ノードまで（`planFeatures` の 1 か所）。
- `ext.Host.Users`（`ext.UserStore`）: `auth` モジュールとコアのユーザーストアを単一ソースで統合するポート。メールアドレス単位のアカウント作成・更新・削除・無効化・パスワード検証（client ごとのレート制限含む）をコアへ委譲し、モジュールのアンインストールやライセンス期限切れ時もパスワード付きコアユーザー（`admin` 同等）のままフォールバックする。また `Chain.Authenticate` は `ext.ErrStopAuth` を含むエラーを受け取った場合に後続の認証器へフォールバックしない。

## 提供を終了したモジュール

2026-12-04 に、次のモジュールの提供を終了した。主要なモジュール（`audit`・`auth`・`history`・`proxysql`、外付けの runtime モジュール）に集中するため。

| モジュール | 内容 |
|---|---|
| `anon`・`greenmask`・`greenmask-mysql` | マスカー |
| `masking` | マスク管理（有償） |
| `diff` | ブランチの比較（有償） |
| `fsx` | Amazon FSx for OpenZFS のストレージ（有償） |

- **すでに入れている環境**: そのまま動く。新しい版は公開されない。`db-branch module remove <名前>` で外せる（従来どおり）
- **新規の導入**: `db-branch module install <名前>` と `POST /v1/modules` は `410 module_discontinued`（CLI は終了コード 1 相当のエラー）で、理由付きで断る。何も記録しない
- **表示**: `db-branch module list` は `(discontinued)`、コンソールは「提供終了」バッジを付ける。`available` には載せない（`modules.listed` が `*` でも同じ）
- **ノードを足す・作り直すとき**: クラスターが記録している提供終了のモジュールは、新しいノードには入らない（索引に無く、入れに行っても毎回失敗するため。agent は入れに行かない）。手で `apt install` したものも、クラスターの記録にはしない。そのモジュールを全ノードで使い続けたいなら、ノードを足す前に入れる版を手元に残し、不要なら先に `db-branch module remove <名前>` で外す
- **APT**: 次のリリースから、`db-branch-anon`・`db-branch-greenmask`・`db-branch-greenmask-mysql`・`db-branch-masking`・`db-branch-diff`・`db-branch-fsx` は APT の索引に載らない（一覧は `scripts/apt-discontinued-packages`）。入っているものは、そのまま残る。`apt update` は失敗しない
- **拡張点**: `pkg/ext` の `Masker`・`MaskPolicy`・`Storage` などは 1.0 の公開契約なので残す。同梱するモジュールも公式のモジュールも無い。自分で作って組み込むことはできる
- **ライセンス**: `license.FeatureMasking`・`license.FeatureDiff` の定数は互換のため残す。プランの説明と料金ページからは外した

## プラグイン互換性・起動タイムアウト・部分障害の扱い

- **プロトコル版と後方互換性（`Handshake.ProtocolVersion`）**: `pkg/ext/plugin` の `Handshake.ProtocolVersion` は互換性を保つ追加変更（`Info`・`StartArgs` へのフィールド追加や新ポート追加）では `1` のまま維持し、古いモジュールバイナリ（例: `0.1.4`）もそのまま読み込めるようにする。破壊的変更（既存フィールドや既存 RPC シグネチャの削除・意味変更）を行う場合のみ `ProtocolVersion` を上げる。
- **ホスト側ブローカーストリームのネゴシエーション（`Info.HostStreams`）**: モジュールは `Plugin.Info` で対応するホスト側ストリーム（`StoreID`・`BranchesID`・`APIID`・`UsersID` 等）を宣言する。`HostStreams == 0` の古いバイナリには既存ストリーム（`StoreID`・`BranchesID`・`APIID`）のみを渡し、`UsersID` 等の新設ストリームは開かない。未対応ストリームの accept 待ちタイムアウトによる `[ERR] plugin: plugin acceptAndServe error` は出さず、使われないサービスとして無視する。
- **起動・設定・報告の独立性と期限**:
  - プラグイン起動（`StartTimeout` 既定 10 秒）とライフサイクル RPC（`Info` / `Start` / `Configure` の `ControlTimeout` 既定 10 秒）には期限を設ける。`Load`・`Start`・`Configure` はモジュールごとに並列実行し、1 つのモジュールがハング・失敗しても他のモジュールやエージェント本体の起動を止めない。
  - `Load` や `Start` に失敗・タイムアウトしたモジュールは稼働中一覧（`/v1/capabilities`・`/v1/modules`・ハートビートの `modules`）に含めず、`ModuleProblems` に原因を記録し、`Start` はバックグラウンドで指数バックオフ（5 秒〜5 分）により再試行する。動いている他のモジュールはそのまま報告されるため、1 つの不調でノードの `modules` が空 `{}` になることはない。
  - 単一ノード構成でも `GET /v1/updates` のノード報告に稼働中モジュール一覧と `ModuleProblems` を含め、ロールアウト完了判定と失敗理由の特定が正しく動く。
- **パッケージ更新時のエージェント再起動集約**: `db-branch` パッケージは `/usr/lib/db-branch/modules` と `db-branch-restart` の dpkg `interest-noawait` トリガーを持ち、同一トランザクションで `db-branch` とモジュール（`db-branch-proxysql` など）を更新・導入・削除しても `db-branch.service` の再起動をトランザクション末尾の 1 回にまとめる。
