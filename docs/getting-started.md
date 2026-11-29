# Getting Started：サンプル Base と初回ガイドツアー

db-branch を導入した直後に、手元のダンプファイルなしで動作確認できる **サンプル Base（`shop`）のワンクリック作成** と、初回ログインした管理者向けの **ガイドツアー** を備えています。

## サンプル Base（`shop`）について

組み込みの合成データセット `shop` には、EC サイトを模擬した以下の 4 テーブルが含まれています。

| テーブル | 件数 | 主なカラム |
|---|---|---|
| `customers` | 10,000 | `id`, `name`, `email`, `created_at` |
| `products` | 100 | `id`, `name`, `price` |
| `orders` | 50,000 | `id`, `customer_id`, `status`, `created_at` |
| `order_items` | 50,000 | `order_id`, `product_id`, `quantity` |

MySQL と PostgreSQL の両方に対応しています。

- **MySQL**: 既定ではカタログの **MySQL 8.0 系**の最新パッチを使用します（既に MySQL 8.0 系のランタイムが導入済みであれば再利用します）。`shop` データベースにテーブルが作成されます。
- **PostgreSQL**: 既定ではカタログの **PostgreSQL 18 系**の最新パッチを使用します（既に PostgreSQL 18 系のランタイムが導入済みであれば再利用します）。デフォルトの `postgres` データベースにテーブルが作成されます。

> [!TIP]
> 既定を 1 つ前の LTS／メジャー系列（MySQL 8.0 / PostgreSQL 18）にしているため、サンプル Base から作成した Branch で `branch upgrade`（MySQL 8.0 → 8.4、PostgreSQL 18 → 19）をすぐに試せます。任意の版を指定したい場合は API の `runtime` または CLI の `--runtime` を使用してください。

> [!NOTE]
> 対応ランタイムが未インストールの場合、サンプル Base 作成時に既定系列（または指定版）のランタイムを自動ダウンロード・インストールします（目安: MySQL は x86_64 で約 80 MB / arm64 で約 800 MB・所要 30〜60 秒、PostgreSQL は約 10 MB・所要 15〜30 秒）。既に導入済みの場合は約 5 秒で完了します。

## Web コンソールから作成する

1. 管理者アカウント（`admin`）でログインします（初期パスワード設定後に初回ガイドツアーが自動で開きます）。
2. Base がまだ 1 つもない状態の空画面では、**Sample Base** カードからエンジン（MySQL / PostgreSQL）を選んで **Create a sample Base** を押します（名前は `shop` で作成されます）。既に他の Base がある場合は、**Bases** 画面上部の **Sample base** ボタンからドロワーを開き、名前・エンジン・配置ノードを指定して **Create a sample Base** を押します。
3. 作成完了後、**Branches** 画面から `shop` を元にしたブランチを作成し、表示された接続 DSN を使ってクエリを実行できます。

### サンプルクエリ例

```sql
SELECT o.status,
       COUNT(DISTINCT o.id) AS orders_count,
       SUM(oi.quantity * p.price) AS revenue
FROM orders o
JOIN order_items oi ON oi.order_id = o.id
JOIN products p ON p.id = oi.product_id
GROUP BY o.status
ORDER BY revenue DESC;
```

## CLI・API から作成する

CLI からは `db-branch base create-sample` で作成できます。

```sh
# MySQL 8.0 系のサンプル Base "shop" を作成して完了まで待機
db-branch base create-sample

# PostgreSQL 18 系で別名指定、完了を待たずに返却
db-branch base create-sample --engine postgres --name pgshop --no-wait

# 特定のランタイム版を明示指定して作成
db-branch base create-sample --runtime mysql@8.4.13 --name shop84
```

REST API では [`POST /v1/bases/sample`](api.md)（必要権限: `base.create`）を使用します。同名 Base が既に存在する場合は `409 already_exists` が返ります。

## 初回管理者ガイドツアー

初期パスワード設定を完了した `admin`（`scope: full`）ユーザーが初めてコンソールを開くと、以下の流れを案内するインタラクティブツアーが自動表示されます。

1. **ようこそ**: サンプルデータから最初のブランチ作成までの全体像
2. **サンプル Base の作成**: エンジン選択とワンクリック作成（既に `ready` な Base がある環境では作成・待機ステップを自動スキップ）
3. **作成完了の待機**: ランタイム取得と Base ロードの進捗確認
4. **ブランチ作成**: 既存の Base を壊さず Copy-on-Write で即時分岐
5. **接続 DSN のコピー**: 接続文字列をコピーしてアプリやクライアントから利用
6. **次のステップ**: 運用ドキュメント・REST API リファレンスへの案内

ツアーはいつでもスキップでき、左下のアカウントメニューから **Take the tour**（日本語表示では **ツアーを開始**）を選ぶと最初から再表示できます。完了／スキップ状態はユーザー単位のプリファレンス（`GET/PUT /v1/account/preferences`）に保存されます。

## ユーザー画面（Portal）のガイドツアー

一般ユーザー（`admin` / `scope:full` 以外）が初めてユーザー画面（Portal）を開くと、以下の流れを案内するインタラクティブツアーが自動表示されます（`admin` / `scope:full` ユーザーには自動表示されませんが、右上のアカウントメニューから **Take the tour** / **ツアーを開始** を選んでいつでも開始できます）。

1. **ようこそ**: ユーザー画面でできることの全体像
2. **ブランチの作成**: コピー元の Base 選択、ブランチ名の入力、有効期限（TTL）の指定、作成実行（完了するとブランチ詳細画面へ自動遷移）
3. **接続情報のコピー**: 接続 URL・CLI コマンド・`.env`・DB クライアント設定のコピー
4. **有効期限の延長**: `Keep for` または `Extend +4h` による TTL 延長
5. **Checkpoint と Reset／削除**: 作業前の Checkpoint 保存、Fork、初期状態への Reset や削除
6. **次のステップ**: SQL ランナーや Account settings の MCP トークン、ドキュメントへの案内

利用できる Base がまだ無い場合や、ロールに `branch.create` 権限が無い場合は、その状況に応じた案内が表示されます。完了／スキップ状態は `tour_seen` としてユーザー単位のプリファレンス（`GET/PUT /v1/account/preferences`）に保存されます。
