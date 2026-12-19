# Sign in with ChatGPT (SIWC)

Use this feature in a Sub2API instance controlled exclusively by the person
authorizing their own ChatGPT plan. Enable it by setting `SIWC_OWNER_USER_ID` to
that person's Sub2API administrator user ID. The HTTP server must bind to a
loopback IP such as `127.0.0.1`. Keep the instance and its PostgreSQL and Redis
under the same person's control, with no public reverse proxy. A persistent
`TOTP_ENCRYPTION_KEY` is required by the server's credential encryptor. Keep it
in the same owner-controlled runtime. Automated Sub2API database exports omit
SIWC grant data. Reauthorize after a restore. The feature is disabled when the
owner ID is zero.

In **Accounts → Edit** for your OpenAI OAuth account, open the SIWC settings and
start browser authorization. Open or copy the authorization link, then choose
your intended ChatGPT workspace. If the
browser cannot open the loopback callback, paste its complete address directly
into the account editor. The callback contains a one-time credential and should
only be entered there. The verified email must match the stored OAuth account,
and the saved SIWC registration also pins its signed subject. The SIWC grant
has separate storage and can be revoked separately.

After binding, select **SIWC API** under **OpenAI request protocol** and save the
account editor to enable the private account action. Reopen the editor to see
the saved protocol and binding status. If the editor reports a partial save,
review the saved SIWC status and retry the remaining changes.
Use **Run Tibo test** to check the streaming path from this Sub2API instance.
To use the private inference routes in the connected app, send the owner's
Sub2API administrator Bearer JWT with `X-Admin-UI-Request: 1` and
`X-Sub2API-SIWC-Account` set to the Sub2API account ID. Supported routes are
`POST /v1/responses`, `POST /v1/chat/completions`, and `POST /v1/messages`.
Public gateway traffic continues through its existing account and API Key
configuration.

For SIWC egress, select eligible proxies in SIWC settings. An empty selection
uses the account's existing proxy, or direct egress when none is configured. A
nonempty selection distributes requests for this account across its available
selected proxies. If all selected proxies are unavailable, the request fails.
Refresh uses the same egress as the inference request that needs it.

If OpenAI reports that the user or workspace is ineligible, check the selected
workspace and the ChatGPT plan. Sub2API returns the upstream eligibility
classification and ends the request. Manage usage or disconnect the app in
ChatGPT settings. If remote revocation could not be confirmed, the editor
reports that the local authorization was cleared and directs you to disconnect
it in ChatGPT. Selecting **Codex** and saving the account disables private SIWC inference
for the account. Setting the owner ID back to zero and restarting turns off
the feature. Revoke first to confirm upstream disconnection before deleting an
account or the owner user. Deletion clears the local grant. Migration
`278_openai_siwc.sql` adds an independent grant table. Existing OpenAI OAuth
credentials remain available for Codex.

See [OpenAI SIWC documentation](https://developers.openai.com/siwc/token-sharing-open-source),
[SIWC terms](https://openai.com/policies/sign-in-with-chatgpt-terms/), and the
[Ranxi SIWC implementation](https://github.com/ranxi2001/sub2api/blob/70fbbaf08dc927d82e28d7051879ec4f09596e15/docs/openai-siwc.md).
