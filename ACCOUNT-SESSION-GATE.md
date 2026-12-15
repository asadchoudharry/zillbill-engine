# Zill Bill account and session management

Status: CODE IMPLEMENTED; final current-session concurrency hardening added after supervisor's recorded vet/test pass. Re-run the gate on the latest head before merge/deploy.

## API contract

All routes require the existing Zill Bill HttpOnly session cookie and are scoped to the authenticated email:

- GET /api/v1/customer/profile — display name, phone, immutable login email, provider, email verification and local-password state.
- PUT /api/v1/customer/profile — update display_name and phone. Email is deliberately not editable; a separate verified email-change workflow is required.
- GET /api/v1/customer/sessions — active device labels, current-device marker, created/last-seen/expiry timestamps. Raw cookie, session token, session hash, raw User-Agent and IP are never returned/stored.
- DELETE /api/v1/customer/sessions/{id} — revoke one account-owned session; revoking the current session clears its cookies.
- DELETE /api/v1/customer/sessions — revoke every other session while preserving the currently authenticated session.
- POST /api/v1/customer/password/change — verifies the current local password, changes the password, keeps the current device and revokes other devices atomically.
- GET /api/v1/customer/security-events — account-scoped login/logout/profile/password/reset/verification/session audit history.

PostgreSQL migrations add customer_profiles and session_id/created_at/last_seen_at/device_label to auth_sessions. JSON development store has equivalent fields. Session last-seen is touched at most once per five minutes. Device label is derived from User-Agent and only the short browser/OS label is persisted. Profile updates synchronize auth_users, SaaS accounts.owner_name and durable session display names. Rektrs ID users can keep their identity-provider login; the existing session-gated first-time Zill Bill password setup remains available. Email is immutable in this release.

Unsafe customer API methods enforce the existing allowed-origin policy. Profile/password/session writes are rate-limited. Passwords and cookies are never added to audit records.

## Test coverage

internal/engine/session_management_test.go covers JSON and optional disposable PostgreSQL paths: editable profile, account/session display-name synchronization, two devices, current-device identification, no cookie/token disclosure, cross-account session revoke rejection, individual and all-other-session revocation, CSRF origin rejection, current-password enforcement, password rotation, and account-scoped security events.

Supervisor commit f2369cbcffba0dd3e95f4c03ed43dfe0439e7a31 records compile correction, gofmt, go vet and tests PASS for its parent state. A subsequent concurrency hardening commit 7e47838a0cf7f23fdd87f4fb115080c3a912066c locks/verifies the current session row before revoke-others/password-change; re-run gofmt, go vet ./... and go test ./... on this exact head. PostgreSQL path requires ZILLBILL_TEST_DATABASE_URL to point to a disposable database.

Local execution: NOT RUN. Available local Go is 1.23.2 while go.mod requires Go 1.24; GitHub DNS resolution failed in the local container. Do not infer PASS from source review.

## Scope boundary

No restaurant POS repository, POS database, POS authentication, Operqon or Keycloak realm was modified. Native POS SSO remains blocked pending the actual production POS repository and its supported identity/session contract. Staff PINs, operational roles, branches, tables and menus remain owned by that existing system. No deployment performed.
