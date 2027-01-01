# API

> 狀態：草稿
> 日期：2026-12-28

資料表見 [schema.md](schema.md)。

## 共同規則

- **格式**：請求和回應都是 JSON，欄位用 `snake_case`。
- **時間**：一律是 UTC，例如 `2026-12-28T10:01:00Z`，由前端轉成當地時間。
- **登入**：除了登入、登出和健康檢查，都要先登入，否則回 401，不存在的路徑也一樣。
- **別人的網站**：回 404，和不存在一樣，不透露它存在。

### Session

登入後，伺服器給一串隨機的 token，放在 cookie `__Host-session`，屬性是 `HttpOnly; Secure; SameSite=Strict; Path=/`。資料庫只存它的雜湊。登入 7 天後到期，不會自動延長。可以同時在多個裝置登入。

### 防 CSRF

瀏覽器會自動帶上 cookie，所以 `POST` 和 `PATCH` 都要帶 header `X-CSRF-Protection: 1`，登入和登出也要。沒帶就回 403。`GET` 不會修改資料，不需要帶。

### 錯誤

錯誤用 `application/problem+json`（RFC 9457）：

```json
{
  "type": "/problems/duplicate-url",
  "title": "This URL is already monitored",
  "status": 409
}
```

| 狀態碼 | `type` | 什麼時候 |
|---|---|---|
| 400 | `/problems/invalid-json` | JSON 格式錯誤，或內容太大 |
| 401 | `/problems/login-required` | 沒登入，或 session 過期 |
| 401 | `/problems/wrong-login` | 帳號密碼錯誤 |
| 403 | `/problems/csrf-header-missing` | 沒帶防 CSRF 的 header |
| 404 | `/problems/not-found` | 路徑或網站不存在，或網站不是你的 |
| 409 | `/problems/duplicate-url` | 網址已經新增過 |
| 422 | `/problems/invalid-fields` | 欄位的內容不合規則、缺少欄位，或有多餘的欄位 |
| 429 | `/problems/too-many-attempts` | 登入嘗試太多次，或同時登入的人太多。`Retry-After` 寫要等幾秒 |
| 500 | `/problems/internal` | 伺服器自己出錯，原因只寫在 log |

**例外**：網址和 header 合計超過約 20 KB 時回 431，內容是純文字，不是上面的格式。這由 Go 的 HTTP 伺服器直接回，請求不會進到我們的程式。

## 登入和登出

### `POST /api/login`

```json
{ "login_name": "owner", "password": "..." }
```

- 成功：204，並設定 cookie。
- 失敗：401。帳號不存在和密碼錯誤的回應一樣，不透露帳號存不存在。

**限制次數**：同一個帳號名稱失敗 5 次，就回 429，直到第 1 次失敗後滿 15 分鐘。這段期間密碼正確也一樣。

- 依帳號名稱計算，不依 IP：攻擊者可以換 IP，但不能換要猜的帳號。不存在的帳號也算，否則 429 會透露帳號存在。
- 登入成功就歸零。被擋下的請求不算失敗。
- 次數只放在 API 的記憶體，重啟後歸零，攻擊者每次最多多猜 5 次。有多個 API 時會各算各的，到時要改。
- 代價：知道帳號名稱的人可以故意猜錯，讓你登入不了。檢查和通知不受影響，已經登入的也能繼續用。

**同時最多只算 1 個密碼雜湊**，其他的登入最多等 3 秒，等不到就回 429。雜湊故意算得很慢，不限制的話，大量登入會用光 CPU，拖慢檢查和通知。代價是攻擊者每次送不同的名稱，就能占滿這個隊伍：實測一台電腦就能讓正確的登入試 43 次、等 3 分鐘。上線前會在 nginx 依 IP 限制登入次數（#20），現在還沒有。

v1 沒有註冊的 API，帳號用指令建立，改密碼也是。改密碼會登出那個帳號的所有裝置。

### `POST /api/logout`

刪除 session 並清掉 cookie。一律回 204，沒登入也一樣。

## 網站

網站的回應都是這個格式：

```json
{
  "id": 7,
  "name": "My site",
  "url": "https://example.com/",
  "status": "up",
  "last_checked_at": "2026-12-28T10:01:00Z",
  "disabled_at": null,
  "created_at": "2026-12-01T08:00:00Z"
}
```

`status` 是 `pending`、`up` 或 `down`。`disabled_at` 有值時，`status` 停在停用當時，前端要顯示「已停用」。

### `GET /api/sites`

回 200 和 `{ "sites": [ ... ] }`，包含已停用的，才能重新啟用。數量很少，不分頁。

### `GET /api/sites/{id}`

回 200 和一個網站。

### `POST /api/sites`

```json
{ "name": "My site", "url": "https://example.com/" }
```

- 成功：201 和新的網站，`status` 是 `pending`。
- 網址不合規則：422。只接受 `http` 和 `https`，而且不能指向內網。只要不是一般公開位址就算內網；網域查到的位址裡有一個是內網，就整個擋下。
- 已經新增過：409，並附上 `site_id` 和 `disabled`。`disabled` 是 `true` 時，前端提示使用者重新啟用。

新增時檢查過網址還不夠，**每次連線前都要再檢查一次**，因為網域之後可能改指到內網。

### `PATCH /api/sites/{id}`

```json
{ "name": "New name" }
```

- 成功：200 和更新後的網站。
- 只能改名稱。帶了 `url` 等其他欄位就回 422，不會默默忽略。

換網址等於換一個監控對象：停用舊的，再新增一個。

### `POST /api/sites/{id}/disable`

停止檢查和通知，並結束還沒結束的中斷。回 200 和更新後的網站。已經停用時結果一樣，不會再做一次。

### `POST /api/sites/{id}/enable`

重新開始檢查，`status` 回到 `pending`。回 200 和更新後的網站。已經啟用時結果一樣，**不會把失敗次數歸零**。

## 可用率

### `GET /api/sites/{id}/availability?days=30&tz=Asia/Taipei`

| 參數 | 預設 | 規則 |
|---|---|---|
| `days` | 30 | 1～30，包含今天 |
| `tz` | `UTC` | 時區名稱，決定一天從幾點開始。只支援差整數小時的時區，其他回 422 |

```json
{
  "availability": 0.9993,
  "days": [
    { "date": "2026-12-28", "success_count": 1410, "failure_count": 30, "availability": 0.9792 },
    { "date": "2026-12-29", "success_count": 0, "failure_count": 0, "availability": null }
  ]
}
```

- 可用率 = 成功 ÷（成功 + 失敗），不算「無法判斷」。
- 沒有資料時是 `null`，不是 0，也不是 1。
- 資料來自每小時統計，**最近一兩小時的檢查可能還沒算進去**。

## 中斷紀錄

### `GET /api/sites/{id}/outages?limit=50&before=123`

由新到舊。`limit` 預設 50，最多 100。`before` 是中斷編號，只回比它舊的；第一頁不用帶。

```json
{
  "outages": [
    {
      "id": 12,
      "started_at": "2026-12-28T10:01:00Z",
      "ended_at": "2026-12-28T10:04:00Z",
      "cause": "timeout",
      "end_reason": "recovered",
      "notifications": [
        { "kind": "down", "channel": "discord", "status": "failed", "sent_at": null },
        { "kind": "recovered", "channel": "discord", "status": "sent", "sent_at": "2026-12-29T12:30:00Z" }
      ]
    }
  ],
  "next_before": null
}
```

- 還在中斷時，`ended_at` 和 `end_reason` 是 `null`。
- `status` 是 `failed` 的通知，前端要顯示「通知失敗」。
- `next_before` 是 `null` 就沒有下一頁。中斷紀錄不會刪除，會越來越多，所以要分頁。

## 健康檢查

### `GET /api/health`

給外部的監控服務用，不用登入。

- 正常：200 和 `{ "status": "ok" }`。
- 不正常：503 和 `{ "status": "unavailable" }`。

以下全部符合才算正常：

- **資料庫連得上。**
- **worker 還在檢查網站**：看啟用中的網站裡，最近一次檢查是多久以前。API 有回應不代表還有人在檢查，所以看的是檢查的成果。沒有啟用中的網站時，這一項算正常。
- **TimescaleDB 的背景工作正常。**
- **磁碟空間足夠。**
- **通知送得出去**：沒有卡太久或剛失敗的通知。Discord 短暫故障不算。

回應不寫是哪裡壞了，因為任何人都看得到；原因寫在 log。

## 還沒決定

1. 健康檢查的門檻：多久沒檢查、磁碟剩多少、通知卡多久，才算不正常？通知失敗後，多久恢復成正常？
