# GitHub Repository Settings

`/cpf:specforge init` projects the `.github/` files (workflows,
CODEOWNERS, dependabot, PR and issue templates) but does not change
repository settings. Apply the settings below once per repository.
Replace `{owner}/{repo}` in each command, or run from a clone where
`gh` resolves it.

## 1. CODEOWNERS

Replace every `@OWNER` in `.github/CODEOWNERS` with a GitHub user or
team that has write access, then commit the change:

```bash
sed -i.bak 's/@OWNER/@your-user-or-org\/team/g' .github/CODEOWNERS
rm .github/CODEOWNERS.bak
```

Do this before enabling code-owner review in step 2: while `@OWNER`
remains, reviews for the listed paths cannot be satisfied.

## 2. Branch Ruleset

The scaffold `ci.yml` calls the managed `ci-base.yml` as job `base`.
All CI results roll up into its `summary` job, which is the only check
to require. GitHub reports it as `base / summary`; copy the exact name
from the checks list of an open pull request if it differs. Requiring
individual jobs instead blocks merges whenever a job is skipped.

```bash
gh api repos/{owner}/{repo}/rulesets -X POST --input - <<'EOF'
{
  "name": "main",
  "target": "branch",
  "enforcement": "active",
  "conditions": {
    "ref_name": { "include": ["~DEFAULT_BRANCH"], "exclude": [] }
  },
  "rules": [
    { "type": "deletion" },
    { "type": "non_fast_forward" },
    {
      "type": "pull_request",
      "parameters": {
        "required_approving_review_count": 1,
        "dismiss_stale_reviews_on_push": true,
        "require_code_owner_review": true,
        "require_last_push_approval": false,
        "required_review_thread_resolution": true
      }
    },
    {
      "type": "required_status_checks",
      "parameters": {
        "strict_required_status_checks_policy": true,
        "required_status_checks": [{ "context": "base / summary" }]
      }
    }
  ]
}
EOF
```

For a single-maintainer repository set
`required_approving_review_count` to `0` and
`require_code_owner_review` to `false`; otherwise the maintainer
cannot merge their own pull requests. Classic branch protection
(`repos/{owner}/{repo}/branches/main/protection`) works as well, with
the same single required check.

**Merge queue:** the required check must also run on the queue's branch, or
the queue waits for it until it times out. The scaffold `ci.yml` has the
`merge_group` trigger for this; upgrade never changes `ci.yml`, so in a
project from an older release add `merge_group:` under `on:` yourself. The
run checks the commits of the merge group. The standalone
`commit-standards.yml` runs only for pull requests and must not be required
together with a merge queue.

**Manual runs** (`workflow_dispatch`) on a branch report the same check for
the same commit as the pull request's run. They check the commits that are
not on the default branch. They cannot see the pull request's title: after
a manual run, look at the pull request's own run before merging.

Projects that add their own jobs to `ci.yml` can either require those
jobs as additional checks or leave them out of the ruleset.

## 3. Merge Settings

Squash merge only, with the pull request title as the squash subject.
The `commit-standards` job validates every commit and the PR title, so
the title that lands on `main` has passed the same check. Merged
branches are deleted automatically.

```bash
gh api repos/{owner}/{repo} -X PATCH \
  -F allow_squash_merge=true \
  -F allow_merge_commit=false \
  -F allow_rebase_merge=false \
  -F delete_branch_on_merge=true \
  -f squash_merge_commit_title=PR_TITLE \
  -f squash_merge_commit_message=PR_BODY
```

`ci.yml` re-runs when the PR title is edited, so a fixed title clears
the check. `ci/github/workflows/commit-standards.yml` is a standalone
alternative for repositories that do not call `ci-base.yml`; using both
runs the check twice.

## 4. Security

- **CodeQL:** init projects `.github/workflows/codeql.yml`, which scans
  the workflow files (`languages: actions`). Add the project's
  languages to its `languages` list. Do not also enable CodeQL
  default setup; it conflicts with the workflow. Code scanning is
  available on public repositories, and on private ones only with
  GitHub Code Security; without it the workflow fails with "Code
  scanning is not enabled", so delete `codeql.yml` in that case.
- **Secret scanning** with push protection:

  ```bash
  gh api repos/{owner}/{repo} -X PATCH --input - <<'EOF'
  {
    "security_and_analysis": {
      "secret_scanning": { "status": "enabled" },
      "secret_scanning_push_protection": { "status": "enabled" }
    }
  }
  EOF
  ```

- **Dependabot alerts and security updates:** init projects
  `.github/dependabot.yml` (GitHub Actions; uncomment npm, pip, cargo,
  or gomod for the ecosystems the project uses). Alerts and security updates are
  repository settings:

  ```bash
  gh api repos/{owner}/{repo}/vulnerability-alerts -X PUT
  gh api repos/{owner}/{repo}/automated-security-fixes -X PUT
  ```

Keep each security scanner in a separate workflow file, as the
scaffold does with `codeql.yml`: failures stay independent, each
scanner gets its own triggers (for example, container scanning only
when a Dockerfile changes), and ownership stays clear. Add Trivy,
Grype, or other container scanners the same way.

## 5. Pins in the Workflows

- **Actions** are pinned to a commit SHA with the version as a comment,
  and runners to an Ubuntu release. cpf upgrades bump them. The
  projected `dependabot.yml` also opens pull requests for them, which
  gives fixes sooner; but `ci-base.yml` is cpf-owned, so after merging
  one the next upgrade reports it as locally modified and writes the new
  version to `.cpf/pending/`. To leave its pins to cpf, add this to the
  `github-actions` entry:

  ```yaml
  exclude-paths:
    - '.github/workflows/ci-base.yml'
  ```

- **Node** comes from `.nvmrc` or `.node-version` in the node root or the
  project root, or a `nodejs` line in `.tool-versions`; without one, a
  pinned node 22.
- **Node linters** are installed from the project's lockfile with its own
  package manager (npm, pnpm, yarn, or bun) at the version
  `packageManager` in `package.json` declares, without lifecycle scripts.
- **Python tools** come from the project's `uv.lock`:
  `uv sync --frozen` with each extra and dependency group that holds ruff,
  black, mypy, pytest, or shellcheck-py. When the lock declares conflicts
  between them, only the default groups are installed: name the ones with
  the tools in `[tool.uv] default-groups`. CI never runs
  `toolchain.sync_command` from the policy, which may run install scripts.
- **mise** is optional: with a mise config in the project, the workflows
  install its tools and use them before any other, node included.

## Reference Copies

`ci/github/` holds reference copies of the projected files
(`CODEOWNERS.template`, `dependabot.yml`, `PULL_REQUEST_TEMPLATE.md`)
for comparison after an upgrade. The live files are under `.github/`.
