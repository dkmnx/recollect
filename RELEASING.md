# Releasing Recollect

The engine, the OpenCode adapter, and the DSH adapter release independently. An
engine tag starts the release workflow. An adapter tag does not.

The two version numbers are independent. Engine `v0.1.1` and adapter `0.1.1`
can exist at the same time. They are different tags for different products.
Create both tags on one commit only when you intend to ship both.

## Placeholders

Replace these before you run a command.

| Placeholder | Use                                       | Example  |
| ----------- | ----------------------------------------- | -------- |
| `vX.Y.Z`    | Engine tag and engine changelog heading   | `v0.2.0` |
| `vA.B.C`    | Adapter tag and adapter changelog heading | `v0.1.2` |
| `A.B.C`     | Adapter version in npm commands           | `0.1.2`  |

## Before any release

- Confirm `main` is green in CI. A job cancelled with zero steps because
  GitHub failed to acquire a hosted runner (most often macOS) never ran; re-run
  failed jobs with `gh run rerun <run-id> --failed --repo dkmnx/recollect`.
- `main` is protected. Land changelog and version commits through a pull
  request; direct pushes are rejected.
- Install `git` and `gh`. The Go toolchain and analysis tools come from
  [CONTRIBUTING.md](CONTRIBUTING.md).
- Run the checks in [CONTRIBUTING.md](CONTRIBUTING.md).
- Update the changelog for the part you release.
- Leave the install examples in `README.md`, `adapters/opencode/README.md`, and
  `adapters/dsh/README.md` unchanged. They use `@latest` or a `vX.Y.Z`
  placeholder and do not need a version bump.

## Engine release

`main` is protected, so the changelog lands through a pull request and the tag
is created only after the merge.

1. Create a branch `release/vX.Y.Z` from an up-to-date `main`.
2. Add a `## [vX.Y.Z] - YYYY-MM-DD` section and the compare link to
   `CHANGELOG.md`.
3. Commit and push the branch.
4. Open a pull request into `main`, for example titled
   `docs: add the vX.Y.Z changelog` with the `documentation` label.
5. Wait for the pull request checks to pass, then merge it.
6. Switch to `main`, pull the merge commit, then create and push the tag. Do
   not tag before the merge.

   ```sh
   git switch main
   git pull --ff-only
   git tag -a vX.Y.Z -m "vX.Y.Z"
   git push origin vX.Y.Z
   ```

7. Watch the `Release` workflow. It runs tests and the audit, then passes the
   matching changelog section to GoReleaser with `--release-notes`. The workflow
   is defined in [release.yml](.github/workflows/release.yml) and the archive
   list in [.goreleaser.yaml](.goreleaser.yaml). A missing changelog section
   fails before anything is published.
8. Verify the run and the release.

   ```sh
   gh run list --repo dkmnx/recollect --workflow release.yml --limit 1
   gh release view vX.Y.Z --repo dkmnx/recollect
   ```

   Assets are `recollect_<version>_<os>_<arch>.tar.gz`, or `.zip` on Windows.
9. Run one archive and the install script.

   ```sh
   sh scripts/install.sh --version vX.Y.Z --dir /tmp/recollect-check
   /tmp/recollect-check/recollect version
   ```

10. Confirm the release badge shows the new tag.
11. Delete the release branch locally and on `origin`.

    ```sh
    git branch -d release/vX.Y.Z
    git push origin --delete release/vX.Y.Z
    ```

## Adapter release

Each adapter publishes to npm independently. The OpenCode version is in
`adapters/opencode/package.json`; the DSH version is in
`adapters/dsh/package.json`. This flow also needs `npm`. OpenCode additionally
needs `bun` and the `opencode` CLI. When the minimum engine version changes,
record it in the adapter changelog and in the Requirements section of the
adapter README.

1. Add a `## [vA.B.C] - YYYY-MM-DD` section to that adapter's `CHANGELOG.md`.
2. Bump the version without creating a tag.

   ```sh
   cd adapters/opencode # or adapters/dsh
   npm version A.B.C --no-git-tag-version
   ```

   `--no-git-tag-version` stops npm from creating a local `vA.B.C` tag. Pushing
   that tag would start the engine release workflow.
3. Verify the package. For OpenCode:

   ```sh
   bun test
   bun run typecheck
   npm publish --dry-run
   ```

   For DSH:

   ```sh
   node verify.mjs .
   npm publish --dry-run
   ```

   The verifier also asserts `engines.dsh` admits the newest published DSH
   across all npm dist-tags. A failure there means widen the range in
   `package.json` and `README.md` before publishing. The weekly `dsh-compat`
   workflow runs the same guard between releases.

4. Create a branch from `main`, commit the version and the changelog, and push
   the branch. Open a pull request into `main` and merge it once checks pass.
   Then switch to `main` and pull (`git switch main && git pull --ff-only`).
5. Publish the package.

   ```sh
   npm publish --access public
   ```

6. Tag the published commit on `main`. Use the matching adapter tag prefix.

   ```sh
   # OpenCode:
   git tag -a opencode-recollect-vA.B.C -m "opencode-recollect vA.B.C"
   # DSH:
   git tag -a dsh-recollect-vA.B.C -m "dsh-recollect vA.B.C"
   git push origin <adapter-tag>
   ```

7. Verify the published version.

   ```sh
   npm view opencode-recollect version
   opencode plugin add opencode-recollect@A.B.C
   npm view dsh-recollect version
   # Desktop is Electron-managed; install there through the GUI.
   dsh plugin --profile <other-profile> add dsh-recollect@A.B.C
   ```

Adapter tags do not match the engine workflow pattern `v*`. They are markers
until adapter workflows exist.

## Releasing both

Create both tags on one commit only when you ship both. Use the engine tag from
the engine section and the adapter tag from the adapter section. The numbers do
not have to match.

Land the changelog and version commits on `main` through pull requests, then tag
`main` after they merge.

```sh
git switch main
git pull --ff-only
git tag -a vX.Y.Z -m "vX.Y.Z"
git tag -a opencode-recollect-vA.B.C -m "opencode-recollect vA.B.C"
git tag -a dsh-recollect-vA.B.C -m "dsh-recollect vA.B.C"
git push origin vX.Y.Z opencode-recollect-vA.B.C dsh-recollect-vA.B.C
```

The engine tag runs GoReleaser. Publish each adapter with npm as above.

## Changelog links

Keep the tag series separate.

- Engine: compare the previous engine tag to the new engine tag.
- OpenCode adapter: compare `opencode-recollect-vA.B.C` tags.
- DSH adapter: compare `dsh-recollect-vA.B.C` tags.
- First release: use the initial commit
  `9ddfd25cb1f64ff34c071785c27100c5caa5ae71`.

Use the adapter tag for new adapter links. Early adapter releases may link to
an engine tag because both tags were created on one commit. Never point an
engine entry at an adapter tag.

## Tags and versions are immutable after publish

If you push a wrong tag, cancel the `Release` run before deleting the tag.
`gh run cancel` only works while the run is still in progress. Deleting the tag
does not stop a running workflow or remove a GitHub release the run created.

```sh
gh run list --repo dkmnx/recollect --workflow release.yml --limit 1
gh run cancel <run-id> --repo dkmnx/recollect
git tag -d vX.Y.Z
git push --delete origin vX.Y.Z
gh release delete vX.Y.Z --repo dkmnx/recollect --yes
gh release view vX.Y.Z --repo dkmnx/recollect
```

If the run already finished, the last two commands delete the GitHub release it
created and confirm it is gone. Deleting a GitHub release does not recall copies
users already downloaded. Fix a released version with a new patch release.

- After `npm publish`, do not reuse the version. Bump the patch and tag again.
- Do not move a published tag.
