# Web sign-in

Visitors read public repositories. The owner signs in to see private ones, review and merge. A session ends after 7 days without a visit, and 30 days after sign-in at most. Opening a page renews it (at most once an hour); background requests do not. A session opened with a link never outlives the token that made the link.

## Two ways in

- **One-time link**: `ermite web login` (admin token or a token with every scope) prints a link valid once, for 60 seconds. Use it the first time.
- **Passkey**: press "Sign in with a passkey" on `/-/login`. Add one from `/-/passkeys` while signed in. Up to 20.

The cookie is `Secure`: plain `http` works only on localhost.

## Passkey requirements

`ERMITE_PUBLIC_URL` must be `https` (or `http://localhost`) with a **host name, not an IP**. A passkey only works on the name it was registered for. On `http://127.0.0.1:…` passkeys are off (the log says `passkeys disabled`).

## Manage sessions

```sh
ermite web passkey list
ermite web passkey remove <id>
ermite web logout --all
```

Signing out in a browser only deletes its cookie, and is best effort: a page loading in another tab at that moment can set it back, and a copy of the cookie stays usable until it expires, renewable up to the session's 30-day end. When it must be definitive, use `ermite web logout --all`. Removing a passkey, `logout --all`, or revoking a token with every scope signs out every device and voids pending login links. Rotating `ERMITE_ADMIN_TOKEN` does not: run `ermite web logout --all` after it. If you lose every device, `ermite web login` still works.
