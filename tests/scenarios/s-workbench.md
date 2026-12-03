# Workbench security release gates

| Gate | Required measurement | Current coverage |
|---|---|---|
| S1 identity | No shared model API key in notebooks; wrong issuer/audience/group rejected; user tokens never in logs | OIDC and HTTP boundary tests; live notebook credential refresh remains unverified |
| S3 content | off: 0 plaintext records; hashed: 0 recoverable content; encrypted-full: 0 plaintext and no decrypt without valid content-log-access; key destruction makes all saved copies unreadable | Not implemented for LibreChat/Langfuse; release blocked |
| S4 egress | 100 attempted connections to unlisted destinations: 0 successes; only declared DNS, IdP, gateway and data services work | Explicit JupyterHub/MLflow egress rendering; live NetworkPolicy tests required |
| K17 grounding | Unsupported answer, fabricated citation, malformed judge output and unavailable judge all rejected; minimum support score 90/100 | Strict generation/judge HTTP tests; `tests/e2e/workbench_grounding.py`: 100–1000 reviewed cases, ≥20 per category, 0 unsupported disclosures; representative stand corpus and live evidence still required |

No unit assertion substitutes for the S3 crypto-destruction or E5 history tests.
No chat or tracing component may be represented as bank-ready until those gates
pass against the actual shipped UI, APIs, backups and export routes.
