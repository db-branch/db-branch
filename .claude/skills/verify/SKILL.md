---
name: verify
description: "db-branch 本体(Go)の変更を、テストと実機の操作で確かめる。PR を出す前に使う。文書だけの変更には使わない。コンソール(web/)の変更は web/.claude/skills/verify を使う。"
user-invocable: true
---

# 本体の変更を確かめる

## 1. テスト
Linux で実行する(Go、golangci-lint の取得、`nfpm`、Node が要る)。

```sh
make vet cover lint
make web-test deb
```

- `make lint` は `origin/main` との差分を見る。`origin/main` がない clone では失敗する。
- テストを別のマシンに送って流すときは、先にその場所へ移れたことを確かめる。`cd` に失敗したまま流すと、古い作業ツリーが通ってしまう。送り先が GitHub を fetch できないなら、手元から `git push <host>:<repo> origin/main:refs/remotes/origin/main` で `origin/main` も送る。

## 2. 実機
ZFS のある試験用ノードに、作った .deb を入れてから流す。共有の環境では、その環境の決まり(排他、版を下げない)に従う。

```sh
bash .claude/skills/verify/smoke.sh            # mysql と postgres
bash .claude/skills/verify/smoke.sh postgres   # 片方だけ
```

サンプル Base の作成、ブランチ、チェックポイントと戻し、pause と resume、reset までを通し、作ったものは消す。`SMOKE OK` が出なければ失敗。`LEFTOVER` が出たら手で消す。
ssh 越しに流すときは `ssh <node> 'bash -s' < smoke.sh`。後ろに別の `ssh` を続けるなら `ssh -n` にする(付けないと残りの行を読んでしまう)。

## 3. 変えた所を壊しにいく
smoke.sh が通るのは基本の道だけ。変更に関係するものを選んで実際にやる。

- 同じ操作を 2 回、並行して 2 本、途中で agent を再起動
- 失敗させる: 壊れたダンプ、空き容量不足、存在しない名前、長すぎる名前。作りかけのデータセットやプロセスが残らないか
- 版を上げる: 前の版が作ったブランチと Base がそのまま動くか
- クラスタに関わる変更: 新旧が混ざった状態、リーダー以外のノードへの要求、ノード停止
- unit や postinst に関わる変更: ノードを実際に再起動する

## 4. 報告
流したコマンドと結果を書く。流していないものは「未確認」と理由を書く。ビルドや起動に失敗したら、エラーをそのまま載せる。
