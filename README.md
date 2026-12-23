# nixpkgs-update-notifier

Notifies you of build failures for [nixpkgs-update](https://nix-community.github.io/nixpkgs-update/) (aka [`r-ryantm`](https://github.com/r-ryantm)), by email, in a Matrix room, or via any other service that [apprise-go](https://github.com/unraid/apprise-go) supports.

This is a fork of [asymmetric/nixpkgs-update-notifier](https://github.com/asymmetric/nixpkgs-update-notifier), a Matrix bot that people message to choose their packages. This version has no bot: the `sub`, `unsub`, `follow`, `unfollow` and `subs` commands and the per-room subscriptions are gone. You run your own instance, and its configuration says which packages to notify about and where to.

## Usage

```console
$ cat apprise-url
mailtos://user%40example.org:password@smtp.example.org?mode=ssl&from=bot@example.org&to=me@example.org
$ nixpkgs-update-notifier -apprise.url-file apprise-url -apprise.follow my-github-handle -apprise.packages foo,python3Packages.bar
```

The URL says where notifications go. Special characters in the user name and password have to be percent-encoded.

- Email: `mailtos://user:password@smtp.example.org?mode=ssl&from=bot@example.org&to=me@example.org`, described in the [Apprise documentation](https://appriseit.com/services/email/). `mode` is `ssl` (port 465) or `starttls` (port 587).
- Matrix: `matrixs://user:password@matrix.example.org/%23room:example.org`, or `matrixs://access-token@matrix.example.org/%21room-id:example.org`. A room is given by its alias (`#` is written as `%23`) or its ID (`!` as `%21`). apprise-go encrypts messages to encrypted rooms, but falls back to plain text if it cannot set up its keys. Encryption has not been tested here.

As it contains a password, the URL is only read from a file, or from the environment variable `NIXPKGS_UPDATE_NOTIFIER_APPRISE_URL`.

- All failures found in a run are sent as one message. Use `-apprise.digest 168h` to send at most one per week.
- You are only notified about logs that are newer than your subscription.
- If sending fails, it is tried again on the next run (see `-timers.check-errors`).
- `-once` checks for failures once and exits, e.g. to run it from a systemd timer. It fails if a message could not be sent.
- `-apprise.test` sends a test message.
- `-apprise.dry-run` prints a message with all packages that are currently failing, instead of sending it.

With the NixOS module:

```nix
services.nixpkgs-update-notifier = {
  enable = true;
  apprise = {
    urlFile = "/run/secrets/apprise-url";
    follow = "my-github-handle";
  };
};
```

## Moving parts

### nixpkgs-update log page

URL: `https://nixpkgs-update-logs.nix-community.org` (configurable via `-url` flag)

The main page is an HTML index of `<a>` links, one per attr path (e.g. `python3Packages.diceware`). Each link points to a per-package page, which in turn lists individual log files named by date (`2024-12-10.log`). Attr path names on this page are **normalized** by the nixpkgs-update bot (e.g. `python3Packages` rather than `python312Packages`).

It scrapes the main page on a timer and stores the normalized attr paths in the `packages` table — this is the canonical set of known packages. It then fetches individual log files to check for build failures.

### packages.json.br

URL: `https://channels.nixos.org/nixos-unstable/packages.json.br`

A brotli-compressed JSON file published with each nixos-unstable channel update. It contains metadata for every package in nixpkgs, keyed by attr path:

```json
{
  "packages": {
    "python312Packages.diceware": {
      "meta": {
        "maintainers": [{ "github": "asymmetric" }, ...]
      }
    }
  }
}
```

This is used exclusively by `-apprise.follow` to look up all packages maintained by a given GitHub handle. Unlike the log page, attr paths here are **denormalized** (e.g. `python312Packages`). They are normalized before storing subscriptions, so that they match the log page's naming.

## Limitations

It has no access to the actual exit code of the nixpkgs-update runners, so it uses a simple heuristic to detect failures - it looks for "errory" words inside the build log.
This is obviously fallible, and can lead to false positives and false negatives -- feel free to report them!

The normalization rules mirror [`filter.sed`](https://github.com/nix-community/infra/blob/master/hosts/build02/filter.sed) from `nix-community/infra`. Some rules normalize to a specific pinned version (e.g. `beam26Packages`, `lua51Packages`) — if upstream changes that canonical version, the rules here must be updated too, or `follow` subscriptions for those package sets will silently stop matching.
