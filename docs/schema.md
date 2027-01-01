# 資料庫 schema

> 狀態：草稿
> 日期：2026-12-28

決定的理由見 [ADR 0001](adr/0001-work-queue.md)、[ADR 0002](adr/0002-check-result-storage.md) 和 [ADR 0003](adr/0003-down-detection.md)。所有時間都用 `timestamptz`，以 UTC 記錄，顯示時再轉換。

## 關係

```
users ──< sessions
  └─────< sites ─── site_states（一對一）
            ├───< check_results（TimescaleDB）──> hourly_stats（自動彙總）
            └───< outages ──< notifications
```

`──<` 表示一個對應很多個。

## 資料表

### `users`：一個使用者一筆

| 欄位 | 型別 | 限制 | 說明 |
|---|---|---|---|
| `id` | bigint | 主鍵 | |
| `login_name` | text | 必填，不重複 | |
| `password_hash` | text | 必填 | 只存雜湊，不存密碼。v1 用密碼登入，之後再加 OAuth |
| `created_at` | timestamptz | 必填 | |

### `sessions`：一次登入一筆

| 欄位 | 型別 | 限制 | 說明 |
|---|---|---|---|
| `token_hash` | text | 主鍵 | cookie 裡 token 的雜湊，資料庫外洩時拿不到能用的 token |
| `user_id` | bigint | 必填，連到 `users` | |
| `created_at` | timestamptz | 必填 | |
| `expires_at` | timestamptz | 必填，有索引 | 登入時間加 7 天，不會延長 |

登出時刪掉那一筆，改密碼時刪掉那個使用者的全部。過期的由 API 每小時清除一次。

### `sites`：一個要監控的網站一筆

只放使用者的設定，很少改。

| 欄位 | 型別 | 限制 | 說明 |
|---|---|---|---|
| `id` | bigint | 主鍵 | |
| `user_id` | bigint | 必填，連到 `users` | |
| `name` | text | 必填 | |
| `url` | text | 必填 | |
| `disabled_at` | timestamptz | | 空的表示啟用中 |
| `created_at` | timestamptz | 必填 | |

唯一限制是 `user_id` + `url`，已停用的也算在內。再次新增停用過的網址時，提示使用者重新啟用。

### `site_states`：一個網站的目前狀態一筆

每分鐘都會改，所以和 `sites` 分開。新增網站時，兩張表在同一個 transaction 各新增一筆。

| 欄位 | 型別 | 限制 | 說明 |
|---|---|---|---|
| `site_id` | bigint | 主鍵，連到 `sites` | |
| `status` | text | 必填，`pending`、`up` 或 `down` | `pending` 表示還沒有判斷結果 |
| `consecutive_failures` | integer | 必填，不小於 0 | 「無法判斷」不改變它，成功時歸零 |
| `first_failed_at` | timestamptz | | 這一輪第 1 次失敗的時間，成為中斷的開始 |
| `last_checked_at` | timestamptz | | 最近一次成功或失敗的檢查時間，「無法判斷」不更新它。比它舊的結果不改變狀態。健康檢查不讀它，改讀 `check_results` |
| `next_check_at` | timestamptz | 必填，有索引 | 排程器找 `next_check_at <= 現在` 的網站 |

### `check_results`：一次檢查一筆

TimescaleDB 的 hypertable，依 `scheduled_at` 每天一個 chunk，保留 35 天。

| 欄位 | 型別 | 限制 | 說明 |
|---|---|---|---|
| `site_id` | bigint | 必填，連到 `sites` | |
| `scheduled_at` | timestamptz | 必填 | 原定時間，用來認出重複 |
| `checked_at` | timestamptz | 必填 | 檢查開始的時間，用來判斷哪個比較新 |
| `outcome` | text | 必填，`success`、`failure` 或 `unknown` | `unknown` 是「無法判斷」 |
| `status_code` | smallint | | 最後的狀態碼。有 `error_kind` 時是空的 |
| `error_kind` | text | | `timeout`、`dns`、`tls`、`connect`、`blocked`（被 SSRF 檢查擋下）、`redirect`（重新導向太多次）或 `other` |

主鍵是 `site_id` + `scheduled_at`，也就是擋住重複的唯一限制。

### `outages`：一次中斷一筆

不會自動刪除，`notifications` 也是。

| 欄位 | 型別 | 限制 | 說明 |
|---|---|---|---|
| `id` | bigint | 主鍵 | |
| `site_id` | bigint | 必填，連到 `sites` | |
| `started_at` | timestamptz | 必填 | 第 1 次失敗的時間 |
| `ended_at` | timestamptz | 不早於 `started_at` | 空的表示還在中斷 |
| `cause` | text | 必填 | 例如 `404` 或 `timeout`，寫在通知裡 |
| `end_reason` | text | `recovered` 或 `disabled` | 和 `ended_at` 同時有值，或同時是空的 |

**一個網站同時最多只有一筆還沒結束的中斷**，由資料庫的唯一索引保證。

### `notifications`：一則通知一筆

| 欄位 | 型別 | 限制 | 說明 |
|---|---|---|---|
| `id` | bigint | 主鍵 | |
| `outage_id` | bigint | 必填，連到 `outages` | |
| `kind` | text | 必填，`down` 或 `recovered` | |
| `channel` | text | 必填，v1 只有 `discord` | |
| `status` | text | 必填，`pending`、`sent` 或 `failed` | 試了 24 小時還送不出去，或 Discord 回 400，就是 `failed` |
| `created_at` | timestamptz | 必填 | 24 小時從這裡開始算 |
| `sent_at` | timestamptz | | 送達時間 |

唯一限制是 `outage_id` + `kind` + `channel`，同一則通知不會建立兩次。它擋不住重複**送出**，那是需求接受的。

同一個網站的通知照 `id` 的順序送，前一則還是 `pending` 就先等。

## 不是一般資料表的東西

### `hourly_stats`：自動彙總

每個網站每小時一筆，依 `scheduled_at` 分組，保留 35 天。

| 欄位 | 說明 |
|---|---|
| `site_id`、`hour` | 哪個網站、哪個小時（UTC） |
| `success_count`、`failure_count` | 成功和失敗的次數，不含 `unknown` |

可用率 = 成功 ÷（成功 + 失敗）。

### PGMQ 的 queue

| queue | 訊息內容 |
|---|---|
| `checks` | `site_id`、`scheduled_at` |
| `notifications` | `notification_id` |

## Discord webhook

v1 只有我一個使用者，webhook 放在 `.env`，不存進資料庫。它是機密，不能寫進 log。開放其他人使用時，再改成每個使用者各自設定，存進資料庫並加密。

## 哪些動作在同一個 transaction

| 動作 | 改到的東西 |
|---|---|
| 排程 | 更新 `next_check_at`，放進 `checks` |
| 檢查完成 | 新增 `check_results`，更新 `site_states`；狀態有變時，新增或結束 `outages`、新增 `notifications`、放進 `notifications` queue；最後刪除 `checks` 的訊息 |
| 停用網站 | 填上 `disabled_at`；有還沒結束的中斷就結束它，`end_reason` 是 `disabled`，不產生新的通知；已經是 `pending` 的照樣送出 |
| 重新啟用 | 清空 `disabled_at`；狀態改回 `pending`，失敗次數歸零，重設 `next_check_at` |

**檢查完成時要先看網站是否已停用。** 已停用就只存結果，不改狀態、不開中斷、不通知。

**鎖定的順序都是先 `sites`，再 `site_states`**，包含停用和重新啟用，否則會互等。檢查完成時，還要在鎖住 `sites` 之前先新增 `check_results`，理由見 [ADR 0001](adr/0001-work-queue.md#worker-怎麼處理一個工作)。
