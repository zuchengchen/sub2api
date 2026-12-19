# Sign in with ChatGPT (SIWC)

SIWC uses a ChatGPT plan authorization through the official OpenAI Responses
endpoint. The selected upstream account remains subject to its group, model,
concurrency and quota settings.

## Enable SIWC on an existing account

1. In **Admin → Accounts**, edit an OpenAI OAuth parent account and open
   **OpenAI request protocol**.
2. For browser authorization, open the authorization link and select the
   intended ChatGPT workspace. After consent, paste the complete loopback
   callback address from the browser into the account editor. The browser may
   display a connection error on the loopback page. Enter the one-time
   callback only in the account editor.
3. To use encrypted credentials kept in **Credential Guard**, choose
   **Authorize with saved password / 2FA**. The SIWC task uses the packaged
   local Worker. A consent or verification prompt can require browser
   authorization to finish.
4. Select **SIWC API**, save, then reopen the account to confirm the selected
   protocol and binding. Run the account connection test and confirm that the
   stream completed. The bound indicator confirms that the grant was saved.
5. Call the gateway with an ordinary Sub2API API Key from a group that can
   schedule the account. The supported entry points are `POST /v1/responses`,
   `POST /v1/chat/completions` and `POST /v1/messages`. They use the same SIWC
   grant and upstream Responses endpoint. Select **Codex** and save to return
   to the account's existing Codex protocol.

In the account's proxy field, either use a single proxy or select
**Multiple proxies (distribute by request)** and choose the allowed proxies.
The request obtains its proxy before using its grant. If a request refreshes
the grant, the refresh uses that same exit. If all selected proxies are unavailable, the
request fails.

If OpenAI returns `subscription_sharing_user_not_eligible`, check the workspace
chosen during authorization and its ChatGPT plan eligibility. The eligibility
error ends the current request. Model quality requires a separate evaluation.

## Authorization connections

For a separate registration on the same account, use **Authorization
connections** in the account editor. Create a SIWC connection, complete browser
authorization and select the authorized connection. A registration without
inference permission cannot serve inference. Use **Use existing account route**
to return to the previous account route. Revocation affects the chosen
connection. If remote revocation cannot be confirmed, disconnect the
corresponding app in ChatGPT Settings.

To use Excel BPS, create a **BPS** connection in the same panel, complete
browser authorization with the intended workspace, then select that connection.
Use **Single proxy** for the account when authorizing and refreshing the
connection. Only explicitly selected managed BPS connections serve inference.
Call `POST /v1/responses` with an ordinary API Key in a group that can schedule
the account. Chat Completions, Messages, the compact endpoint, and dedicated
image endpoints require a connection that supports those endpoints.

## Release and rollback

Install the embedded server and its matching reauthorization Worker from the
same customized GitHub Release. The managed runtime resolves the Worker asset
from the server's embedded release URL. Keep the credential encryption keys
and existing Redis session configuration with the deployment.

The startup migration reconciles pre-existing SIWC authorizations with the new
storage. Pending callbacks from before the upgrade need a new authorization
session. Keep the previous binary, database and Worker configuration for
rollback. Before restoring the previous binary, select the existing account
route on accounts using managed connections, drain and stop the upgraded API
and Worker, then run the upgraded binary with `--prepare-siwc-rollback` under
the same service user, working directory and environment. Start the previous
version only after the preparation succeeds. Old and new binaries must not
serve rotating grants concurrently. Retain the new connection tables and their
encryption key for future upgrades.

[Ranxi SIWC source and protocol details](https://github.com/ranxi2001/sub2api/blob/70fbbaf08dc927d82e28d7051879ec4f09596e15/docs/openai-siwc.md)
