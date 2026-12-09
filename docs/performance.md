# パフォーマンス特性とサイジングガイド

3 ノード検証クラスタ（Ubuntu 24.04.5 LTS / Linux `6.8.0` / OpenZFS `2.2.2` / `db-branch 0.5.1` / `mysql@8.4.13`）において、ベース容量 `1 GiB`〜`20 GiB`、VM メモリ `4 GB`〜`16 GB`、vCPU `2`〜`12`、ZFS ARC 上限 `512 MB`〜`10 GB` の条件で実測した性能特性と運用指針をまとめます。

> [!NOTE]
> 検証環境ノード `branchdb0101m` は AMD Ryzen 9 5900X ベースの KVM 仮想マシン（既定 6 vCPU / 12 GB RAM、Swap 0、ZFS `tank` `recordsize=16K` / `compression=lz4` / `atime=off` / `xattr=sa`）です。絶対値（TPS 等）はストレージ・CPU 性能に依存しますが、比率・スケーリング傾向・設定のトレードオフは構成設計の指標になります。

---

## 1. 主要ベンチマーク結果（サマリ）

| 観点 | 実測結果（中央値） | 備考 |
|---|---|---|
| **Branch 作成時間**（MySQL 8.4） | **2.94〜3.54 s**（`perf-1g / 10g / 20g` で同一） | API 応答は `10〜102 ms`、ZFS clone + `mysqld` 起動 + `SELECT 1` 疎通込み |
| **作成直後の ZFS 使用量** | **約 692 KiB**（`708,608` B、`perf-20g`） | 実データコピー 0 B。60 秒書き込み（InnoDB 論理書込 1.78 GiB）後も **665 MiB** に収束 |
| **Fork / Reset / Delete** | Fork（稼働中）`3.29 s` / Fork（Checkpoint）`6.02 s` / Reset `1.48 s` / Delete `1.69 s` | `perf-1g` 5 回中央値 |
| **Checkpoint 保存 / 復元** | 保存 **94〜118 ms**（安定後）、復元 **4.6〜5.5 s** | データ量非依存。200 個保持時でも保存 `382.6 ms` |
| **History 巻き戻し** | tx=100: **6.3 s** / tx=1,000: **8.6〜9.0 s** / tx=10,000（実リプレイ 5,000 件）: **33〜41 s** | スナップショット復元（約 0.3 s）後は binlog リプレイ件数に比例 |
| **バージョンアップグレード**（`8.4.13 → 9.0.1`） | `--check-only`: **316〜373 ms** / 実行: **7.6〜7.7 s** | `1g / 10g / 20g` でサイズ非依存 |
| **Base Refresh**（`perf-1g`） | 合計 **63.5 s**（`mysqldump \| gzip` `10.0 s` + 再ロード `53.6 s`） | dump サイズ 438 MiB |
| **同時 Branch 作成**（`perf-10g`） | 5 並列 **4.76 s** / 10 並列 **7.81 s**（全本数 `SELECT 1` 完了まで） | 直列作成より大幅に高効率 |
| **同時起動可能ブランチ数**（既定 BP `128 MB`） | 4 GB: **4 本** / 8 GB: **10 本** / 12 GB: **15 本** / 16 GB: **20 本** | 実測 RSS は約 **408〜410 MB/本**（ZFS ARC 50% 設定時） |

---

## 2. なぜコピー不要でも高密度・高速なのか（ZFS ARC の共有メカニズム）

Linux の汎用ファイルシステム（btrfs / ext4 / XFS）のページキャッシュは `struct inode` の `i_mapping`（`struct address_space`）に紐づくため、スナップショットやサブボリュームを分岐すると物理ブロックが同じでも別々のページキャッシュが確保され、メモリ効率が低下します。

一方、OpenZFS の ARC（`module/zfs/arc.c`）は **`(spa, dva, birth)`（プール・物理ブロックアドレス・生成世代）** をキーとしてハッシュ管理するため、CoW クローン上の複数ブランチが同じ未変更ブロックを読んでも **ARC 上には 1 ブロック分しか保持されず**、さらに `lz4` 圧縮状態のブロック（compressed ARC）も保持できます。

### 実測: ZFS クローン vs btrfs スナップショット（2 GiB 同一ファイル連続読込）

| 実験対象 | 初回（cold） | 2 つ目のクローン / スナップショット直後 | キャッシュ消費の変化 |
|---|---|---|---|
| **ZFS clone** | 4.083 s（501.6 MB/s） | **0.924 s（2,217.1 MB/s / 4.4x 高速）** | ARC `+1,962 MB` → 2 つ目は **`+1.3 MB`**（`dd_hit 100%`） |
| **btrfs snapshot**（`--direct-io=on`） | 4.259 s（480.9 MB/s） | 5.384 s（380.4 MB/s） | OS Cached `+2,051.8 MB` → 2 つ目で **`+2,048.3 MB`（二重確保）** |
| **MySQL Branch ×2**（100 万行スキャン） | Branch A: **8.462 s**（`dd_hit 32.6%`） | Branch B: **4.274 s（1.98x 高速）** | ARC 増加ゼロ（**`dd_hit 100.0%`**） |

> [!IMPORTANT]
> **OpenZFS 2.3 以降での `direct=standard` に関する注意**
> 本試験環境（Ubuntu 24.04 / OpenZFS 2.2.2）では `direct` プロパティが存在しないため、InnoDB の `O_DIRECT` I/O も ARC に乗り共有されます。OpenZFS 2.3.0 以降（Ubuntu 25.04+/26.04 LTS 等）では新設されたデータセットプロパティ `direct` の既定値が `standard`（`O_DIRECT` 時に ARC をバイパス）になりました。OpenZFS 2.3+ 環境で複数ブランチ間の共有 ARC キャッシュを効かせたい場合は、該当プール／データセットへ `zfs set direct=disabled` の適用を検討してください。

---

## 3. メモリ配分: 「小 InnoDB BP + 大 ZFS ARC」が最適

同一ノード（16 GB RAM / 6 vCPU、`perf-20g`）上で、各ブランチの `innodb_buffer_pool_size`（128 MB / 512 MB / 2 GB）とノードの `zfs.arc_max`（2 GB / 6 GB / 10 GB）を組み合わせて比較しました。

### 4 ブランチ同時稼働（`oltp_read_only` t=4、20 GiB ベース共有）

| 構成 | フェーズ | 合計 TPS | `mysqld` 合計 RSS | ARC 使用量 | ARC `dd_hit` | 残 `MemAvailable` |
|---|---|---|---|---|---|---|
| BP `2 GB` ×4 + ARC `2 GB` | cold | 1,189.95 | 10,500.5 MB | 2,022.8 MB | 30.96% | 2,510.4 MB |
| BP `2 GB` ×4 + ARC `2 GB` | **warm** | **1,100.43** | **10,512.7 MB** | 2,053.4 MB | 22.32% | 2,465.8 MB |
| BP `128 MB` ×4 + ARC `10 GB` | cold | 1,194.97 | 2,213.4 MB | 5,737.2 MB | 54.49% | 6,925.9 MB |
| BP `128 MB` ×4 + ARC `10 GB` | **warm** | **1,346.06** | **2,234.2 MB** | 10,200.2 MB | **75.77%** | 2,599.2 MB |

- 各ブランチのバッファプールを大きくしてもプロセス間でメモリは共有できないため、**合計 RSS が 4.7 倍（10.5 GB）に膨らみ、同時起動可能数が激減するうえ warm TPS も低下（-18%）** します。
- `db-branch` 既定の **`innodb_buffer_pool_size=128MB`＋大きめの ZFS ARC（50%〜）** を維持すると、共有キャッシュのヒット率（75.8%）で上回りながらメモリ使用量を 1/5 に抑えられます。

---

## 4. VM / ノードのリソーススケーリング特性

### 4.1 ZFS ARC 容量・ノード RAM スケーリング（`perf-20g`, `--rand-type=zipfian`）

| 条件 | ARC 実効サイズ | `read_only` t=4 warm TPS | ARC `dd_hit` | `read_only` t=16 cold TPS | `read_write` t=4 warm TPS |
|---|---|---|---|---|---|
| 12 GB / ARC 512M (R2) | 0.5 GiB | 330.45 | 8.65% | 778.21 | 142.89 |
| 12 GB / ARC 2G (R2) | 2.0 GiB | 360.69 | 15.11% | 858.95 | 149.86 |
| 12 GB / ARC 6G (R2) | 6.0 GiB | 444.97 | 33.64% | 956.04 | 159.92 |
| 4 GB / ARC 50% (R3) | 1.9 GiB | 356.31 | 15.81% | 803.16 | 102.69 |
| 8 GB / ARC 50% (R4) | 3.9 GiB | 398.82 | 24.68% | 911.03 | 157.92 |
| 12 GB / ARC 50% (R1) | 5.8 GiB | 459.18 | 33.77% | 1,050.06 | 154.57 |
| 16 GB / ARC 50% (R5) | 7.8 GiB | 496.12 | 43.04% | **1,135.18** | 193.11 |

### 4.2 vCPU スケーリング（12 GB RAM 固定、Ryzen 9 5900X ホスト）

| vCPU | `read_only` t=4 warm TPS | `read_only` t=16 cold TPS | `read_only` t=16 warm TPS |
|---|---|---|---|
| 2 vCPU | 413.46 | 757.69 | 759.24 |
| 4 vCPU | 402.37 | 792.20 | 920.61 |
| **6 vCPU** | **459.18** | **1,050.06** | **951.19** |
| 12 vCPU | 431.06 | 923.62 | 824.70 |

物理コア数に余裕がある **4〜8 vCPU（本環境では 6 vCPU）** がスイートスポットです。ホスト物理コア数と同数の 12 vCPU を割り当てると、KVM スケジューリング・ZFS カーネルスレッドとの競合により却って高負荷時 TPS が低下します。

---

## 5. ZFS 設定と運用上の注意（`recordsize` / 履歴記録 / ノイジーネイバー / 連続書込）

1. **`recordsize=16K` の必須性（`16K` vs `128K`、`perf-1g` t=8 60 秒）**:
   - `oltp_write_only`: **884.62 TPS (16K)** vs 490.94 TPS (128K)（p95 13.22 vs 29.19 ms）
   - `oltp_read_only warm`: **1,991.50 TPS (16K)** vs 696.78 TPS (128K)（**2.86 倍高速**）
   - `oltp_read_write warm`: **604.42 TPS (16K)** vs 299.98 TPS (128K)（**2.01 倍高速**）
   - 圧縮比は `128K` が有利（`1.34x` vs `1.07x`）ですが、部分書き換えによるライトアンプリフィケーションが甚大になるため、`db-branch` がベース作成時に設定する **`recordsize=16K` を維持してください**。
2. **History 記録（`--record`）の負荷**:
   - 書き込み特化（`oltp_write_only` t=8）でのスループット差は **390.43 TPS (ON) vs 422.35 TPS (OFF)**（約 **-7.6%**、binlog 生成増加は 60 秒あたり +9.7 MiB）。実運用での履歴有効化によるペナルティは小さく、多くのケースで常時有効にできます。
3. **Checkpoint 多数の保持**:
   - 保持数 0 → 50 → 200 個で、保存所要時間は `81.6 ms → 158.1 ms → 382.6 ms`、復元は `3.71 s → 4.53 s → 4.84 s` と緩やかに伸びますが、定常ワークロードの性能劣化はありません。
4. **ノイジーネイバー（重書込との同居）**:
   - 同一ノードで別ブランチが `oltp_write_only t=16`（575 TPS）を実行すると、共存する読み取りブランチの `read_only t=4` は **639.21 TPS（p95 8.58 ms）→ 149.02 TPS（p95 58.92 ms）** まで影響を受けます。大規模なバルクロードや高負荷テストは専用ノードへ分ける運用が有効です。
5. **高頻度ランダム書込の連続実行とフラッシュ待ち**:
   - 同期 `fsync` を伴う `oltp_read_write`（`t=8〜16`）を間断なく数分以上連続実行すると、ZFS の dirty/anon データ掃き出し負債（`txg` 書き込み追いつき）により、途中から 220–245 TPS → 約 93 TPS へ段階的に低下します。下位ストレージや InnoDB Redo 容量（100 MB〜4 GB で差なし）ではなく ZFS フラッシュ待ちであり、間に 2 分の休止が入ると再び ~244–250 TPS に回復します。

---

## 6. 圧縮効率（TPC-H SF10）

Sysbench データのランダム文字列では `compression=lz4` の圧縮比は `1.01x〜1.03x` でしたが、より実務的なリレーショナルスキーマを持つ TPC-H SF10（8 テーブル計約 8,660 万行、raw `.tbl` `10.38 GiB`）を `mysql@8.4.13`（`recordsize=16K` / `compression=lz4`）へロードして測定した結果は以下の通りです。

| 項目 | 測定値 |
|---|---|
| Raw `.tbl` 合計 | `10.38 GiB`（`11,145,550,186` B） |
| MySQL `data + index` 合計 | **`17.85 GiB`**（data `13.18 GiB` + index `4.68 GiB`） |
| ZFS 実使用容量（`USED`） | **`9.68 GiB`**（`logicalused` `17.47 GiB`、**`compressratio 1.81x`**） |
| 作成直後のブランチ `USED` | **`812 KiB`**（`831,488` B） |

`recordsize=16K` のランダム I/O 最適化を保ったまま、InnoDB 論理容量と比較して **約 45.8%（約 8.17 GiB）の実ストレージ削減** が得られました。

---

## 7. ノードサイジングの目安（既定のバッファ 128 MB）

配置スケジューラ（`internal/domain/placement.go`）は、ノードのメモリ予算 `min(RAM * 0.75, RAM - ARC_max)` と、稼働中のブランチの見積もりの合計を比べます。1 本あたりの見積もりは `branch.memory_mb`（既定 128 MB）にエンジン・構成ごとの固定分を足したもので、既定（`branch.mysql_profile=light`、`branch.mysql_performance_schema=false`）は次のとおりです（Settings で変更可。詳細は [resource-limits.md](resource-limits.md)）。

| エンジン | 固定分 | 1 本あたりの見積もり | 根拠（負荷時の実測） |
|---|---|---|---|
| MySQL (`light`, 既定) | 160 MB | **288 MB** | RSS 256〜269 MB（8.0 / 8.4 / 9.6、PSS 236〜246 MB） |
| MariaDB (`light`, 既定) | 96 MB | **224 MB** | RSS 205〜211 MB（10.11 / 11.4、PSS 191〜197 MB） |
| PostgreSQL | 64 MB | **192 MB** | PSS 158〜168 MB（9 プロセスの共有メモリを二重に数える RSS ではなく PSS） |

`sys` スキーマでの調査などで `performance_schema` が必要な場合は `branch.mysql_performance_schema=true` を設定します（固定分が自動で加算され、MySQL は +160 MB で合計 448 MB になります）。従来のエンジン既定設定（`innodb_log_buffer_size=64M`、`table_open_cache=4000` 等を含む）に戻す場合は `branch.mysql_profile=standard` と `branch.mysql_performance_schema=true` を設定してください（固定分 448 MB、合計 576 MB）。

あわせて、ノードが報告する `MemAvailable` から見積もりと 256 MB の余裕を引けないときも配置を断ります。

| ノード RAM | 推奨 ARC 上限 (`zfs.arc_max`) | 予算 | MySQL 上限 (`light` 既定 / `standard`) | PostgreSQL の上限 | 想定用途 |
|---|---|---|---|---|---|
| **4 GB** | 50% (2 GB) | 2 GB | **7 本** / 3 本 | 10 本 | 小規模評価・単一ユーザー検証 |
| **8 GB** | 50% (4 GB) | 4 GB | **14 本** / 7 本 | 21 本 | 小チーム向け開発ノード |
| **12 GB** | 50% (6 GB) | 6 GB | **21 本**（実機 `5,980 MiB` 予算で 20 本） / 10 本 | 約 30 本（検証クラスタで 31 本を確認） | CI / AI エージェントサンドボックス標準構成 |
| **16 GB+** | 50% (8 GB) | 8 GB | **28 本** / 14 本 | 42 本 | 複数サービス統合・大規模データ（10–20 GB 級）共有 |

MySQL・MariaDB・PostgreSQL を混在させた場合は、エンジンごとの見積もりを合算します。

- 使わないブランチを `db-branch branch pause` で停止しておくとプロセスのメモリ（MySQL `light` で約 130〜260 MB）が解放され、ストレージ差分だけを保持したまま稼働密度を高められます。
