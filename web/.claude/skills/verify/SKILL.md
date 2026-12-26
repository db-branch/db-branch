---
name: verify
description: "Web コンソール(web/)の変更を、テストとブラウザ操作で確かめる。PR を出す前に使う。"
user-invocable: true
---

# コンソールの変更を確かめる

## 1. テストとビルド
```sh
make web-test web demo
```

## 2. ブラウザで操作する
静的デモ(ブラウザ内の偽の agent)を headless のブラウザで操作し、ブランチ作成、チェックポイント、reset まで通す。

```sh
npm i --prefix /tmp/pw playwright@1.58.2   # 初回だけ
NODE_PATH=/tmp/pw/node_modules node web/.claude/skills/verify/console-smoke.cjs /tmp/shots
```

- 手元の Chrome を使うなら `CHROMIUM_CHANNEL=chrome` を付ける。
- `CONSOLE SMOKE OK` が出なければ失敗。`failed.png` を見る。
- 撮った画面は開いて見る。テストが通っても、崩れや訳し忘れは画面にしか出ない。
- ボタンの名前を変えたら、このスクリプトも直す。

## 3. 変えた画面を壊しにいく
幅 400px、日本語表示、空の一覧、長い名前、権限のないユーザー、API がエラーを返す場合、連打。

偽の agent で確かめられるのは画面の動きまで。API の形を変えたときは、`DBB_AGENT=https://<node>:7080 npm --prefix web run dev` で本物につなぎ、本体の verify も流す。

## 4. 報告
流したコマンドと結果、見た画面を書く。確かめていないものは「未確認」と書く。
