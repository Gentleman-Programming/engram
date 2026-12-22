# Privacy

Engram has no telemetry, analytics, or advertising. Your memories are stored in a SQLite database on your machine, in `~/.engram` by default.

This program will not transfer any information to other networked systems unless specifically requested by the user or the person installing or operating it, except for the update check described below.

## Update check (on by default)

Engram asks the GitHub API for its latest release number, at most once every 24 hours for local commands. The request contains no memories, project names, or usage data. GitHub receives your IP address, as with any web request. If `GH_TOKEN` or `GITHUB_TOKEN` is set, Engram sends that token to GitHub to authenticate the request.

To turn it off, set `ENGRAM_NO_UPDATE_CHECK=1`. [GitHub's privacy statement](https://docs.github.com/en/site-policy/privacy-policies/github-general-privacy-statement) covers these requests.

## Features you turn on

| Feature | What leaves your machine | Where it goes |
| --- | --- | --- |
| [Git Sync](../DOCS.md#git-sync-chunked) | Memories you export, once you commit and push them | The Git remote you choose |
| [Engram Cloud](engram-cloud/README.md) | Data from the projects you enroll | The server you configure; autosync is off by default |
| Semantic conflict scan (`engram conflicts scan --semantic`) | The memories being compared | The provider behind the `claude` or `opencode` CLI you select |

## Your AI agent

Engram returns memories to the agent you connect it to. That agent may send them to its model provider, under that provider's privacy policy.

## Delete your data

Delete the Engram data directory (`~/.engram`, or the path in `ENGRAM_DATA_DIR`) to remove local memories. Copies you pushed to a Git remote or an Engram Cloud server must be removed there.
