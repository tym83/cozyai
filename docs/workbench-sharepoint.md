# SharePoint document-library ingestion

The `sharepoint` source uses the MIT gosip loader, pinned to commit
`7389cdb9c5df0d234ab63de502ddc3603b8f43be`. It reads SharePoint REST document-library
items and file bytes through the exact provider-approved site origin. It never
uses Graph sharing-link permissions as an ACL and never follows download URLs.
Files are parsed only in the isolated Docling broker; embeddings use the gateway.

Provider source configuration sets `kind: sharepoint`, `endpoint` to the site's
canonical HTTPS URL without a trailing slash, `listID` to the canonical library
UUID, and `groups` to the approved Keycloak paths. The declared source URI must be
exactly `<endpoint>/_api/web/lists(guid'<listID>')`. S3 region/bucket/prefix and
Confluence spaceID are forbidden. The controller binds the knowledge UID and
credentials Secret as for other sources; the worker egress allowlist must permit
only the approved site origin. PDF, DOCX, HTML and Markdown are parser inputs.
Unsupported files are retained as failed work, never silently indexed.

The Secret JSON contains `reader` and `groups`. Each credential's `AccessKey` is
its source user's canonical object UUID; `SecretKey` is a delegated SharePoint
REST access token with exactly `AllSites.Read` scope; `SessionToken` is forbidden.
Application tokens, privileged scopes, mismatched object IDs and tokens with
less than 60 seconds remaining are rejected. This local JWT inspection is a
shape/expiry guard: the source validates signatures and enforces permissions.
The provider's identity integration must refresh and project tokens before
expiry. Projected credential changes fence the old worker configuration; unavailable
refresh fails closed and cannot renew an ACL. No password or refresh token enters
a parser, trace or Kubernetes CR.

Reader and every group use distinct users. Each group user's effective rights
must exactly match that source group: no extra groups, direct grants or elevated
roles. Provision and reconcile this mapping externally; the connector cannot
prove it. Actual file download probes determine view rights, including inherited
restrictions and the case where metadata is visible but downloading is denied.
Only 403/404 deny a group; all other failures reject the complete snapshot. Probed
bytes are discarded. Metadata/version checks bracket probes and the final reader
fetch. The connector never trusts a client-supplied ACL. The existing 840-second
grant expiry keeps source outage and revocation within the 900-second E5 boundary.

Inventory uses ascending indexed item IDs with at most 250 items per response;
it rebuilds each query from the last durable ID, ignoring remote next URLs.
Deleted IDs and folders do not authorize content. Empty pages finish a scan.
Each inventory page commits atomically with its checkpoint; existing queue
fencing/retry/synchronization rules apply. Requests have 15-second deadlines,
operations 60 seconds, response bodies 16 MiB maximum. Redirects, proxy discovery,
SDK retries and writes are disabled. Credentials remain bound to the site/library.

Tests use actual gosip requests to a TLS source: successful fetch, inherited-view
denial, metadata-only access, expired credentials, version changes, redirects,
oversized bodies, durable paging and exact controller library binding. Live
SharePoint acceptance is NOT RUN without the site/group/AppCluster fixture.
Use the existing E5 retrieval driver with a source adapter that commits a real
library/item access revocation, then require zero unauthorized chunks within
900 seconds and retain the independent accessible baseline. Do not delete index
points to simulate revocation. History and trace privacy are separate gates.

License: [gosip MIT](https://github.com/koltyakov/gosip/blob/7389cdb9c5df0d234ab63de502ddc3603b8f43be/LICENSE).
The connector uses its REST client and anonymous auth adapter solely to inject
provider-projected bearer credentials through our bounded transport. Browser,
password, NTLM and application-auth flows are not used.

The newly selected runtime dependency `patrickmn/go-cache` v2.1.0 is
[MIT](https://github.com/patrickmn/go-cache/blob/v2.1.0/LICENSE). Retain both
license notices in the release dependency notices.
