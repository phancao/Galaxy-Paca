# Galaxy-Paca — production deploy (pilot)

Fork của [Paca-AI/paca](https://github.com/Paca-AI/paca) (Apache-2.0), branch làm việc `galaxy-main` (bám tag upstream, hiện tại `v0.9.7`). Xem ADR-038.

## Topology

- Stack compose tên `galaxy-paca`, không mở port ra host.
- Caddy gateway join `galaxy_network` với alias `paca-gateway`.
- Cloudflare tunnel routes `tasks.skyplatform.net` → `http://paca-gateway:80` (ingress được quản lý trên Cloudflare dashboard/API, không phải file trên host).
- TLS ở Cloudflare edge; nội bộ plain HTTP (`SITE_ADDRESS=:80`).
- `ai-agent` + `socket-proxy` **RETIRED 17/07** (profile `retired-use-chatdock` trong overlay — default `up` không bao giờ start; xem mục "Agent surface = ChatDock" bên dưới). Source upstream giữ nguyên (thin-fork: disable, không delete).
- Backup Postgres hằng đêm 02:00 (giờ VN) vào `/backup/paca-postgres`, giữ 14 ngày.

## Deploy / update

```bash
cd ~/Nexus/Galaxy-Paca && git pull
docker compose \
  --env-file deploy/galaxy/.env.galaxy \
  -f deploy/docker-compose.prod.yml \
  -f deploy/galaxy/docker-compose.galaxy.yml \
  up -d
```

(Không cần `--scale ai-agent=0` nữa — `ai-agent`/`socket-proxy` đã bị profile-gate `retired-use-chatdock`; truyền `--scale` cho service ngoài profile sẽ lỗi `no such service`.)

Lần đầu: `sudo mkdir -p /backup/paca-postgres && sudo chown $(id -u):$(id -g) /backup/paca-postgres`, rồi copy `.env.galaxy.example` → `.env.galaxy` và điền secrets (`openssl rand -hex 32`).

## Verify

```bash
docker compose -p galaxy-paca ps
curl -fsS https://tasks.skyplatform.net/api/healthz
```

## User-directory sync (ADR-038 T2 — từ 18/07)

Mọi user Vortex tenant `galaxy` tồn tại sẵn trong Paca **pre-linked**
(`email` + `oidc_sub`) — assign task / notify-bridge / dock-trigger hoạt động
từ ngày 0, trước cả lần SSO đầu tiên. JIT login giữ nguyên: find-by-sub khớp
đúng row đã sync, không bao giờ tạo trùng.

- **Chạy ở đâu**: container `galaxy-app-admin-reconcile` (`~/Nexus/Galaxy-Authz`,
  file `reconcile/paca_user_sync.py`), KHÔNG phải stack Paca. Nguồn: identity
  `GET /internal/users-directory`; đích: `/internal/tenant-users` của Paca, bằng
  bí mật dịch vụ (`GALAXY_INTERNAL_SERVICE_SECRET` phía Paca).
- **Email và `oidc_sub` chỉ đổi từ Identity** (SPA-18928): admin API từ chối hai
  trường này, kể cả khi gọi bằng khoá admin. Vì vậy Galaxy-Authz phải lên bản
  ghi qua `/internal/tenant-users` cho MỌI tenant TRƯỚC khi hạ bản Paca này.
- **Env** (trong `~/Nexus/Galaxy-Authz/.app-admin-reconcile.env`):
  `PACA_USER_SYNC=1` (bật), `PACA_USER_SYNC_TENANTS=galaxy` (**hard guard —
  T7: cấm sync user tenant khác vào instance chung**),
  `PACA_USER_SYNC_DEACTIVATE=0` (mặc định log-only; `=1` mới soft-delete user
  có `oidc_sub` đã rời directory), `PACA_GROUP_PROJECT_MAP` JSON tùy chọn
  (`{"<group-slug>": {"project_id": "<uuid>", "role_name": "Editor"}}`, add-only).
- **Không bao giờ đụng** service accounts: `admin`, `pilot`, `sdd-sensor`,
  `support-bridge`, `pm-bridge`, `galaxy-tasks-agent`, và mọi row
  `is_service=true` (cột `users.is_service`, migration 000023 — Team UI badge
  "Service").
- **Dry-run trước khi bật**: sửa env `DRY_RUN=1` + `ONCE=1` rồi
  `docker compose up -d --force-recreate galaxy-app-admin-reconcile`, đọc dòng
  `[paca-user-sync] dir=… created=…`; ưng rồi bỏ 2 env đó và recreate lại.
- **Verify**: log container có dòng summary mỗi chu kỳ (60s); chạy lần 2 phải
  `created=0` (idempotent). User Vortex mới → có mặt trong
  `GET /api/v1/admin/users` với `email`+`oidc_sub` trong ≤60s.
- Migration 000023 (`is_service`) tự chạy khi api khởi động; đánh dấu 4 service
  user hiện hữu bằng `PATCH /api/v1/admin/users/{id}` body `{"is_service": true}`
  (một lần, đã làm 18/07).

## Mật khẩu riêng của Paca (SPA-19168)

- Tài khoản đã nối đăng nhập Vortex thì không có mật khẩu riêng. Lúc nối lần đầu, mật khẩu cũ bị bỏ ngay trong câu ghi ấy; đặt lại hay đổi mật khẩu bị từ chối. Đăng nhập bằng mật khẩu vào tài khoản đã nối luôn bị từ chối, giống hệt lúc sai tên hoặc mật khẩu.
- Tài khoản có mật khẩu mà chưa nối phải có chủ rõ ràng: nối vào đăng nhập Vortex, hoặc là tài khoản dịch vụ và chỉ dùng khoá API.
- Chưa xong hai điều trên thì không đặt `AUTH_LOCAL_LOGIN_ENABLED=true` ở cửa ra ngoài, kể cả tạm thời.

Xem trước dữ liệu cũ, chỉ đọc và chỉ in số đếm của từng tenant:

```bash
docker compose <các tệp -f như lúc up> run --rm --no-deps --entrypoint /app/api api accounts check
```

- `linked, password still stored`: số còn phải bỏ. Gồm cả tài khoản do lần đăng nhập đầu tự tạo trước bản này; chúng giữ mã băm của một chuỗi ngẫu nhiên không ai biết, không phân biệt được với mật khẩu thật.
- `not linked, administrator, password`: phải đúng một tài khoản đang mở, là tài khoản quản trị khẩn cấp.

Nâng cấp không tự bỏ mật khẩu cũ. Việc ấy không lấy lại được nên làm riêng, có sao lưu.

### Tài khoản quản trị ban đầu (SPA-19262)

Mỗi tenant có một mật khẩu quản trị ban đầu riêng:

- Mỗi tenant, kể cả tenant chính, được sinh một mật khẩu ngẫu nhiên lúc tạo. Chỉ mã băm được lưu; không in ra nhật ký, không ghi ra tệp. Cần một mật khẩu dùng được thì chạy lệnh đổi bên dưới.
- `ADMIN_PASSWORD` không mở được tenant nào có tên. Nó chỉ dùng cho bản cài không đặt tên tenant (`OIDC_TENANT`, `PACA_TENANTS` đều trống), lúc khởi động lần đầu.
- Khởi động lại không đổi mật khẩu đã có.
- Tài khoản đã nối đăng nhập Vortex thì không có mật khẩu.

Xem trước, chỉ đọc và chỉ in số của từng tenant:

```bash
docker compose <các tệp -f như lúc up> run --rm --no-deps --entrypoint /app/api api accounts rotate-admin
```

`password is ADMIN_PASSWORD` so với giá trị đang đặt trong env: bằng 0 chưa chắc là mật khẩu riêng, nếu env đã đổi sau khi tạo tenant.

Đổi thật, mỗi lần một tenant, sau khi đã sao lưu CSDL và được duyệt. Thư mục nhận tệp phải có sẵn, chỉ người vận hành đọc được:

```bash
docker compose <các tệp -f như lúc up> run --rm --no-deps -v <thư mục>:/out --entrypoint /app/api api accounts rotate-admin --apply <tenant> /out
```

- `<tenant>.password`: mật khẩu mới. Cất vào kho bí mật rồi xoá tệp. Tài khoản đã nối thì không có tệp này, mật khẩu đang lưu bị bỏ.
- `<tenant>.undo.sql`: trả lại như cũ bằng `psql -v ON_ERROR_STOP=1 -f`, trên CSDL của đúng tenant ấy. Tệp chứa mã băm cũ, giữ kín như mật khẩu. Tài khoản đã nối hay gỡ nối sau lúc đổi thì lệnh trong tệp không làm gì.
- Hai tệp thuộc root và chỉ root đọc được, vì lệnh chạy bằng root trong container.
- Hai tệp được ghi xong rồi tài khoản mới đổi. Đã có tệp cùng tên thì lệnh dừng, không đổi gì.
- Mọi phiên đăng nhập Paca đang mở của đúng tài khoản ấy bị ngắt ngay sau khi đổi, kể cả khi tài khoản đã nối và không còn mật khẩu để bỏ. Tài khoản khác và tenant khác không bị ảnh hưởng. Lệnh này không thu hồi khoá API: dòng `active API keys` ở bản xem trước đếm khoá còn hiệu lực của tài khoản ấy, cần thì thu hồi riêng.
- Lệnh in `sessions ended` mới là xong. Báo lỗi `THE SESSIONS WERE NOT ENDED` thì chạy lại với thư mục khác. Lượt sau lại đổi mật khẩu: chỉ dùng `.password` của lượt cuối, còn muốn trả lại như ban đầu thì dùng `.undo.sql` của lượt đầu.
- `.undo.sql` không ngắt phiên nào.

Đổi xong mọi tenant thì đặt `ADMIN_PASSWORD` thành một giá trị ngẫu nhiên khác, không dùng ở đâu.

## Plugins

- `plugins/com.galaxy.analytics` — **Analytics** (ADR-038 P3.4): 4 panel agile (Sprint Progress/burndown v1, Velocity, Status Distribution, Sprint Report) — component Module Federation THẬT (không iframe, không chart lib), tự fetch REST same-origin `/api/v1` bằng session của chính user (`credentials: "include"`, phân trang tasks theo cursor `page_size=100`), tính toán client-side + cache 60s; backend cũng là stub WASM trơ. Các phép xấp xỉ "không có history" ghi rõ ở footnote UI — xem `plugins/com.galaxy.analytics/README.md`.

Build + cài prod (mỗi plugin cùng một quy trình):

```bash
cd deploy/galaxy/plugins/<plugin-id>   # com.galaxy.analytics
./build.sh
API_KEY=<paca-api-key> ./install-prod.sh
```

Prod dùng named volume (`backend_plugins`/`frontend_plugins`) nên KHÔNG dùng bước copy của `scripts/install-local-plugin.sh` (script đó cho dev bind-mount); `install-prod.sh` tự `docker cp` vào container api rồi đăng ký qua admin API. Gateway hiện **không set CSP** nên không phải allowlist `frame-src`; nếu iframe SDD trắng thì chỉnh phía SENSOR (bỏ `X-Frame-Options` / set `frame-ancestors` cho phép `https://tasks.skyplatform.net`) — chi tiết trong `plugins/com.galaxy.sdd/README.md`.

**Ai được cài (SPA-18972).** Nền tảng quyết plugin nào chạy; quản trị workspace chỉ tắt được. Khi cần cài hay đổi: đặt `PLUGINS_ADMIN_INSTALL=true`, khởi động lại api, chạy `install-prod.sh`, xoá biến ấy rồi khởi động lại. Cài từ danh mục thì còn phải ghim `PLUGINS_MARKETPLACE_CATALOG_SHA256`.

**Chỉ nạp đúng bản đã cài (SPA-19043).** Lúc cài, api ghi mã băm của mọi tệp; lúc nạp, tệp nào lệch, thừa hay thiếu thì plugin ấy không chạy, migration của nó cũng không chạy, trang Plugins của quản trị nêu lý do. `install-prod.sh` tự gửi mã băm của bản vừa dựng. Plugin cài từ trước chưa có mã băm nên **phải ghim trước khi hạ bản này**, nếu không nó tắt:

```bash
# 1. Dựng plugin từ kho rồi lấy mã băm của bản dựng. Không lấy từ tệp đang nằm trên máy chủ.
cd deploy/galaxy/plugins/com.galaxy.analytics && ./build.sh && ./package.sh <thư-mục-mới>
../../../../scripts/plugin-files-sha256.sh --digest <thư-mục-mới>/backend/com.galaxy.analytics <thư-mục-mới>/frontend/com.galaxy.analytics -
# 2. Ghim trong .env.galaxy: PLUGINS_FILES_SHA256=com.galaxy.analytics=<mã băm>
# 3. Xem trước bằng ảnh mới, cạnh bản đang chạy. Lệnh chỉ đọc, chạy cho mọi tenant.
docker compose <các tệp -f như lúc up> run --rm --no-deps --entrypoint /app/api api plugins check
```

Kết quả in mã băm của tệp trên máy chủ, mã đã ghi, mã đã ghim và plugin có được nạp không. Hai bên lệch thì đừng ghim theo máy chủ: cài lại bản dựng từ kho bằng `install-prod.sh` ngay trên bản đang chạy, rồi xem trước lại. Lần đầu thường lệch vì cách dựng đã đổi. Bản đang chạy chưa ghi mã băm nên vẫn cần ghim; sau khi hạ, cài lại một lần thì mã băm vào CSDL và bỏ ghim được. Lùi về bản cũ không cần làm gì thêm: bản cũ bỏ qua cột mới.

Api và MCP server của Paca phải cùng bản: MCP server mới không nạp công cụ của plugin từ api cũ.

**Không dùng vai chủ trong schema của plugin.** Khi đăng nhập CSDL bằng vai chủ, không gọi hàm, không đọc view trong các schema `plugin_data_*`.

**Dữ liệu của plugin.** Mỗi plugin có một vai CSDL riêng trong từng DB tenant, chỉ thấy schema của chính nó. Vai do kết nối chủ của api tạo lúc khởi động; vai thường ngày (`DB_APP_ROLE`) không được thêm quyền. Thiếu `DB_APP_ROLE` thì không plugin nào được nạp.

Xem trước khi nâng cấp, chạy trong từng DB tenant (chỉ đọc):

```sql
SELECT n.nspname, pg_get_userbyid(n.nspowner) AS owner,
       (SELECT count(*) FROM pg_class c WHERE c.relnamespace = n.oid AND c.relkind IN ('r', 'p')) AS tables,
       (SELECT string_agg(name, ', ') FROM public.plugins
         WHERE 'plugin_data_' || translate(name, '.-', '__') = n.nspname) AS registered
FROM pg_namespace n WHERE n.nspname LIKE 'plugin\_data\_%' ORDER BY 1;
```

Lần khởi động đầu chuyển chủ các schema có cột `registered` sang vai của plugin, không đổi dòng dữ liệu nào (log `plugin data handed to the plugin's own role`). Schema không có plugin đăng ký (gồm cả schema của plugin đã gỡ) thì giữ nguyên, không ai được nhận; cài plugin trùng tên schema ấy bị từ chối (409) tới khi người vận hành quyết giữ, đổi tên hay xoá. Schema có ràng buộc với bảng ngoài nó thì plugin không được nạp, log nêu rõ ràng buộc nào.

Lùi về bản cũ: **tắt mọi plugin trước**, rồi trong từng DB tenant có plugin chạy `REASSIGN OWNED BY <vai plugin> TO <vai chủ>;` (tên vai ở cột `owner` của câu trên) và khởi động api bằng ảnh cũ. Lên lại bản mới thì api tự chuyển chủ lần nữa.

Lần khởi động đầu cũng thu các quyền Postgres cho sẵn mọi vai (`PUBLIC`) trên DB tenant và schema `public`; vai đăng nhập đang có được cấp lại đúng quyền ấy theo tên. Vai đăng nhập tạo **sau** đó phải được cấp `CONNECT` và `USAGE` riêng. Bản cũ chạy được với các quyền đã thu; muốn trả lại như cũ: `GRANT CONNECT, TEMPORARY ON DATABASE <db> TO PUBLIC; GRANT USAGE ON SCHEMA public TO PUBLIC; GRANT EXECUTE ON FUNCTION public.paca_db_tenant() TO PUBLIC;`.

## Agent surface = ChatDock (ADR-037/ADR-038 — từ 17/07)

Bề mặt agent chính thức của Galaxy Tasks là **ChatDock của platform**
(assistant AgentOps `app_id=paca`, migrations `0069`–`0071`), KHÔNG
phải agent OpenHands in-app nữa:

- **Chat chủ động:** dock trên tasks.skyplatform.net resolve assistant qua
  `GET /api/assistants/by-app/paca` → react_agent với 23 tool `paca_*`
  (galaxy-paca-mcp, RS256 act_as per-user — ADR-038 T2) + `wiki_*`
  (galaxy-wiki MCP, tra cứu tài liệu nội bộ theo đúng ACL của user hỏi).
- **Event trigger:** service `dock-trigger` (sibling của notify-bridge, consumer
  group `galaxy-dock-agent`) — task **giao cho** hoặc **@mention** user dịch vụ
  `galaxy-tasks-agent` (Editor 5 project, member "human" kiểu sdd-sensor) → chạy
  assistant paca **thay danh nghĩa NGƯỜI GIAO/NGƯỜI NHẮC** (mint RS256
  `sub=users.oidc_sub` của actor) → agent xử lý bằng tool `paca_*` và LUÔN
  comment kết quả lên task. Bật bằng `DOCK_TRIGGER_ENABLED=true` trong
  `.env.galaxy`; actor chưa từng login SSO (không có `oidc_sub`) bị skip có log.
  At-most-once (ack trước khi dispatch) — crash giữa chừng thì re-assign/
  re-mention lại. Identity trả 429, 5xx hay không kết nối được thì sự kiện được
  giữ lại và đúc token lại theo `Retry-After` (mỗi lần chờ tối đa 60 giây, tối
  đa 6 lần; log `trigger kept`). Bị từ chối thật (401, 403) hay hết lượt thử thì
  ghi một dòng ERROR `trigger dropped` kèm lý do.
- **Skill:** 3 skill PM analyst đã port sang catalog AgentOps
  (`agentops/backend/agentops/paca_skills.py`, app_id=paca, autoload theo
  `when_to_load`) — bản gốc trong `skills/` giữ làm reference cho ai-agent
  dormant.
- **ai-agent + socket-proxy (OpenHands in-app) RETIRED:** profile
  `retired-use-chatdock` trong overlay; KHÔNG xoá source/service (thin-fork).
  Muốn hồi sinh tạm: thêm `--profile retired-use-chatdock` vào lệnh `up` và
  làm theo hai mục ADR-038 T3 bên dưới (giữ nguyên làm tài liệu cho đường
  dormant này).

## Agent skills (AI insights) — reference cho ai-agent dormant

- `skills/` — 3 skill PM analyst cho Paca agent (ADR-038 P3.4), chuyển thể từ prompt của PM service (`pm_service/routers/ai_service.py`) sang MCP tools của Paca: `galaxy-sprint-health` (sức khoẻ sprint 🟢/🟡/🔴, tiếng Việt mặc định), `galaxy-triage` (gợi ý epic/importance/tags), `galaxy-estimate` (story points Fibonacci kèm lý do). Gắn **inline theo từng agent** qua UI (agent → Skills tab) hoặc API — runbook trong `skills/README.md`. Prod KHÔNG cấp key LLM riêng cho agent: toàn bộ traffic đã ép qua platform proxy bằng `LLM_BASE_URL_OVERRIDE` (ADR-038, xem mục Topology). **Bản đang chạy trên ChatDock nằm ở AgentOps** (xem mục trên).

## AI Agents qua platform AI role (ADR-038 T3) — dormant, chỉ khi hồi sinh ai-agent

- `GALAXY_AI_ROLE=paca-ai` (`.env.galaxy`) ép TOÀN BỘ LLM traffic của ai-agent qua identity `/ai/v1` với `model=paca-ai` — proxy resolve role qua `ai_role_assignments` (đổi model tại `/nexus/admin` → AI Models, mục Roles, KHÔNG cần redeploy Paca). Không agent nào cầm key LLM thô.
- **Attribution:** mỗi conversation mint một token RS256 tại `POST vortex-identity:8086/internal/mint-service-token` (header `X-Service-Secret` = `GALAXY_INTERNAL_SERVICE_SECRET`, chép từ `~/Nexus/Galaxy-Nexus/runtime/galaxy-shared/*.env` lúc deploy — KHÔNG commit). Claims: `sub=paca-service@galaxy.internal.nexus`, `act_as` = email user kích hoạt (assign/mention/chat, tra `project_members`→`users`), `act_as_agent=paca-ai` → hiện trong `ai_usage_logs` (`on_behalf_of`/`agent_id`).
- **TTL 900s (trần của mint endpoint):** token được SDK gửi vào sandbox MỘT LẦN lúc mở conversation (kể cả chat resume không gửi lại) — conversation chạy quá 15 phút sẽ 401 ở proxy và fail. Trade-off đã ghi nhận; nếu thành vấn đề thật thì cần cơ chế refresh secret phía agent-server.
- **Network:** ai-agent join `galaxy_network` (alias tường minh `paca-ai-agent`; alias ngầm `ai-agent` đã scan không đụng 17/07). Sandbox agent-server TỰ gọi LLM nên cũng phải join — `SANDBOX_EXTRA_NETWORKS=galaxy_network` (connect sau create, network này bị LOẠI khỏi slot primary để `api`/`gateway` vẫn resolve trên stack network; sandbox tên ngẫu nhiên, không alias → không đụng DNS).
- Bật/tắt (sau khi RETIRED 17/07): thêm/bỏ `--profile retired-use-chatdock` vào lệnh `up` (không dùng `--scale` nữa). Fail-closed: thiếu `GALAXY_INTERNAL_SERVICE_SECRET` khi đã set role → container từ chối start.

## Paca MCP bearer — tool write-backs mang danh user (ADR-038) — dormant, chỉ khi hồi sinh ai-agent

Agent trong sandbox gọi Paca API (tạo task, comment, đổi status, …) qua MCP
server built-in. Ở galaxy mode nó chạy **`PACA_AUTH_MODE=bearer`**: mỗi
conversation, ai-agent mint token RS256 THỨ HAI (cùng mint endpoint, cùng
`X-Service-Secret`) với `aud=paca-api`, `act_as` = **Vortex OIDC sub** của
user kích hoạt (KHÔNG phải email — API map principal qua `users.oidc_sub`,
điền lúc user login SSO lần đầu), `act_as_agent=paca-ai`, rồi đưa vào sandbox
qua env `PACA_MCP_TOKEN` trong MCP config (kênh serialize sẵn có, không log).
API verify qua JWKS của `GALAXY_TRUSTED_ISSUER` và cần
`GALAXY_TRUSTED_ISSUER_CLAIMS=galaxy-nexus` (identity đóng dấu iss logic
`galaxy-nexus`, không phải URL — chỉ nới string-so-sánh claim `iss`, chữ ký
vẫn kiểm đúng một bộ JWKS đó).

API luôn kiểm `aud` bằng `GALAXY_BEARER_AUDIENCE` (trống thì suy ra
`<GALAXY_PORTAL_ORIGIN>/paca-mcp`; không có cả hai thì API từ chối khởi động).
**Trước khi hồi sinh ai-agent**, đổi `aud=paca-api` nó đang mint sang đúng giá
trị này, nếu không mọi lời gọi của nó nhận 401.

**Nguyên tắc principal — fail-closed, KHÔNG bot user:**

- Agent chỉ viết được với đúng quyền của user kích hoạt (assign/mention/chat
  → `actor_member_id` → `project_members`→`users.oidc_sub`). Comment/task
  hiện tên user, kèm attribution agent (`act_as_agent`) trong log API.
- **User kích hoạt PHẢI là user SSO** (đã từng đăng nhập Vortex để có
  `oidc_sub`). User local-password hoặc trigger không rõ actor → token mint
  KHÔNG có `act_as` → API 401 → MCP server expose **0 tool** với lỗi nói rõ
  lý do, không retry (latch chống MaxIterations loop). Không có fallback bot
  user, không header impersonation (`AGENT_HEADER_IMPERSONATION=disabled`
  giữ nguyên; cặp `X-API-Key`+`X-Agent-ID` vẫn bị 401 by design).
- **TTL:** xin `conversation_timeout + 10 phút` nhưng identity clamp cứng
  900s (chặn C2, xem `identity_service/api/internal.py`) — conversation chạy
  quá ~15 phút sẽ mất quyền write-back MCP với lỗi 401 rõ ràng (cùng
  trade-off với LLM token ở trên).
- Image sandbox: `deploy/galaxy/agent-server/Dockerfile` overlay bundle MCP
  của fork lên image upstream — build trên prod host, pin qua
  `AGENT_SERVER_IMAGE=galaxy-local/paca-agent-server:<tag>-galaxy.N`, bump
  suffix mỗi lần rebuild.

## Upgrade theo upstream (pin-and-roll)

1. Đọc release notes upstream + `deploy/upgrade.sh` diff của bản mới.
2. `git fetch upstream --tags`, merge/rebase tag mới vào `galaxy-main` (giải conflict với patch Galaxy).
3. Bump cả 5 `PACA_*_IMAGE`/`AGENT_SERVER_IMAGE` trong `.env.galaxy` cùng lúc.
4. Backup thủ công trước khi up: `docker compose -p galaxy-paca exec -T postgres pg_dump -U paca paca | gzip > /backup/paca-postgres/pre-upgrade-$(date +%Y%m%d).sql.gz`
5. `up -d` như trên. Migration nhúng trong API binary, idempotent, tự chạy.

## Restore

```bash
gunzip -c /backup/paca-postgres/<file>.sql.gz | docker compose -p galaxy-paca exec -T postgres psql -U paca -d paca
```
