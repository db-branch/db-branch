# マスク済みのベースを作る

> **公式のマスカーモジュールは提供を終了しました（2026-12-04）。** `greenmask`・`greenmask-mysql`・`anon`（マスカー）と、有償の `masking`（マスク管理）は提供を終了しています。`base mask` コマンドと対応する公開 API・Web コンソール UI・MCP は、1.0 では公開していません。

## 機密データを含む環境でのやり方

ブランチは本番への書き込みを隔離しますが、ブランチにアクセスできる人や AI エージェントは、そこにあるデータをすべて読めます。生データのベースを作ってからブランチで隠すことはできません。**ベースを作る前に、外部でマスク済みのダンプを用意し、それを読み込んでください。**

```
db-branch base create dev --runtime postgres@18.6 --dump /srv/masked.sql.gz
```

マスク済みのダンプは、利用者が選んだツールで作ります。たとえば次のようなものがあります（いずれも db-branch とは別のプロジェクトで、db-branch は動作を保証しません）。

- [Greenmask](https://docs.greenmask.io/latest/)（PostgreSQL、MySQL）: ダンプしながら変換する
- [PostgreSQL Anonymizer](https://postgresql-anonymizer.readthedocs.io/en/stable/)（PostgreSQL）: 静的マスキングで、コピーしたデータを匿名化する

**どの列をどう変換するかを決め、結果を確かめるのは利用者です。** マスクしたデータでも、多くの場合は個人情報として扱う必要があります。

## すでに入れている環境

導入済みの `db-branch-anon`・`db-branch-greenmask`・`db-branch-greenmask-mysql`・`db-branch-masking` は、そのまま動きます。ただし、新しい版は公開されません。`db-branch module list` とコンソールには「提供終了」と表示され、新規の `db-branch module install`（`POST /v1/modules`）は `410 module_discontinued` で断られます。不要になったら `db-branch module remove <名前>` で外せます。詳しくは [modules.md](modules.md) の「提供を終了したモジュール」を見てください。

## 自分でマスカーを作る

コアの拡張点（`pkg/ext` の `Masker`・`MaskPolicy` など）は、1.0 の公開契約として残しています。自分でモジュールを作って組み込めますが、同梱するマスカーも公式のモジュールもありません。拡張点の仕様は [modules.md](modules.md) を見てください。
