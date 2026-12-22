# smrit

The Smrit command line. It signs in to Smrit and moves a folder of docs into it. It is built for agents as much as for people: when its output is not a terminal it writes JSON, and `smrit help --json` describes every command, flag and exit code.

Documentation: [Smrit CLI](https://smrit.ai/smrit/docs/d/CB8qx47pDhsLuHMwZNdzh), what it is for and how it works.

## Install

On macOS or Linux, Intel or ARM:

```
curl -fsSL https://github.com/smrit-ai/cli/releases/latest/download/install.sh | sh
```

It downloads the latest release, checks it against the release's `SHA256SUMS`, and installs `smrit` into `/usr/local/bin` when that is writable without sudo, else `~/.local/bin`. `SMRIT_INSTALL_DIR` chooses another folder. `smrit upgrade` keeps it current.

Or build it with Go 1.25 or newer:

```
go install github.com/smrit-ai/cli/cmd/smrit@latest
```

## Commands

| Command | What it does |
|---|---|
| `smrit login` | Sign in through your browser. |
| `smrit logout` | Sign out and forget the sign in on this machine. |
| `smrit status` | Show who you are signed in as and what you can see. |
| `smrit call <tool>` | Call any Smrit tool. Pass arguments with `--arg name=value` (repeatable, JSON values are sent as JSON) or as one object with `--json-args '{...}'`. |
| `smrit scan <path>...` | List the files in folders with their git state, links and flags, never their contents. |
| `smrit import <plan>` | Import a plan into Smrit. `--dry-run` previews it and writes nothing. `--resume <run>` carries on a run, skipping what it already imported. |
| `smrit retire <run>` | Remove the files a finished import moved into Smrit, zipping any that git cannot restore. Without `--apply` it only reports. |
| `smrit setup <harness>` | Connect Claude Code, Codex or Antigravity to your organization: its Smrit server pinned to the organization you signed in to, the rule that allows Smrit's tools, and the always on block in its instruction files. It shows the exact diff and writes nothing until `--apply`, keeps every other entry, and backs each file up first: beside it, or for a file in your project under smrit's state folder, never in the working tree. It refuses a file that changed while it ran, and a server entry it cannot read or that carries more than an address. `--block everywhere`, `project` or `both` says where the block goes. Another harness from Smrit's connect page gets its steps printed. |
| `smrit upgrade` | Replace this smrit with the latest release, verified against its checksum. `--check` only reports the latest version. |
| `smrit help --json` | The whole command tree as JSON. |

`--json` forces JSON output in a terminal. `--org` chooses the organization when you are signed in to several.

## How a move works

1. `smrit scan` lists what is in your docs folder, with git state, links and flags, and never reads the contents out.
2. An agent, or you, writes a plan: which files become documents, workbooks or objects, in which space, with which type.
3. `smrit import <plan> --dry-run` shows what would happen, in your organization, and writes nothing.
4. `smrit import <plan>` does it, and can be resumed if it stops part way.
   A document Smrit already holds is not written again. A file that says what the document says today is reported as `exists`, and counts as done. So is a file with the same text as another one in the plan: one document holds both, and the report names the other file. A file that differs is refused, with the document's link and the two choices below.
5. `smrit retire <run>` removes the originals that are now safely in Smrit, and only with `--apply`.

### When Smrit already holds a file

Without a choice, a file is imported only if Smrit does not hold it. To decide otherwise, add to its plan entry:

| Fields | What happens |
|---|---|
| `"on_match": "new"` | It is imported as a new document beside the one already there. Take the field out afterwards: each new run of the plan makes another. |
| `"on_match": "overwrite", "document_id": "...", "base_revision": N` | It becomes a new revision of that document, in the same space, unless the document has changed since revision N. The earlier text stays in its history. |

The refusal prints both, filled in, but `overwrite` only for a document in the space the file is planned for. A choice is for one file; there is none for a whole run. While an import runs, a document it wrote and a person then edited keeps the edit: the file is reported as failed. A server that does not take these fields yet refuses the files that carry them, and imports the rest as before.

The same text is looked for in the whole organization, so an `exists` file may be in another space, or in an archived document, and nothing is then added to the space you planned. The report says which: `match` in the JSON has the document, its `space`, and whether it matched by `name` or by `text`. One report looks up the space of at most 50 documents matched by `text`. For any others `space` is empty, no `overwrite` is offered, and the command says how many there were (`not_looked_up` in the JSON).

### When links are left as they were written

A run that stops before its last step leaves documents whose links still name files of the folder. A fresh run finds those documents and writes nothing to them, so it exits 1 and names the run to carry on with `--resume`. When this machine has no such run, it prints the `overwrite` fields that complete them.

## What it will not do

- Import a file that looks like it holds a secret, or whose name says it does. There is no override.
- Scan your home folder, anything above it, or a hidden folder.
- Write to a public space.
- Delete a README, a licence, an agent instruction file, or a file a build or a docs site uses.
- Delete anything that is not safely in Smrit, in the zip, or in git.
- Change a harness's settings or instruction files without `--apply`, write through a symbolic link, overwrite a settings file it cannot parse, or touch a server entry named smrit that points anywhere but Smrit.
- Talk to any server but Smrit's own, and GitHub for `smrit upgrade` alone. Every address is built in; the hosts are listed under Security.

## Sign in and credentials

`smrit login` opens your browser and signs in. The credentials are kept in the macOS keychain, or in a file only you can read where there is no keychain, and are never printed. For scripts and agents without a browser, set `SMRIT_TOKEN`.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | The command did what was asked. |
| 1 | The command ran but some items failed, were skipped or were left unfinished. |
| 2 | The command line was wrong: an unknown command or flag, or a missing argument. |
| 3 | There is no usable sign in; run `smrit login`. |
| 4 | The request was refused, by the server (permissions or limits) or by smrit (a folder it will not scan, or an import plan in which every entry not already in Smrit is refused). |
| 5 | The server could not be reached or failed; try again later. |
| 6 | This version of smrit is too old for the server; install a newer release. |

## Security

The hosts the CLI connects to are built in, and nothing in a release build changes them:

| Host | What for |
|---|---|
| `mcp.smrit.ai` | Signing in, every Smrit tool call, and importing documents. Your credentials are sent here and nowhere else. |
| `trove.smrit.ai` | Uploading the files an import stores as objects, each to an address Smrit gives for that one file. No credential of yours goes with them. |
| `github.com`, `objects.githubusercontent.com`, `release-assets.githubusercontent.com` | `smrit upgrade` only: the latest release, its checksums and its binary, from the `smrit-ai/cli` releases. No credential of yours goes with them. |

`smrit login` also opens Smrit's sign in page in your browser, and listens on 127.0.0.1, on your own machine, for the browser to come back.

To report a vulnerability, use GitHub's private vulnerability reporting on this repository (Security, then Report a vulnerability). Please do not open a public issue for it.

## Licence

MIT. See [LICENSE](LICENSE).
