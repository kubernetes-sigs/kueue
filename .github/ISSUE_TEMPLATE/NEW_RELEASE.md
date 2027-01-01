---
name: 📦 New Release
about: Propose a new release
title: 📦 Release v0.x.0
assignees: mimowo, tenzen-y
labels: area/release

---

## Release Checklist
<!--
Please do not remove items from the checklist
-->
> **Note:** To retry a command, post it again as a new comment (`Re-run all jobs` skips already-processed comments; `Re-run failed jobs` still works for failed downstream jobs).
- [ ] Check that every pull request that removed or changed a feature gate has a release note. Run `git fetch upstream --tags --force` and `pip install -r hack/releasing/requirements.txt`, then run the script below, and run `/set-release-note` on each pull request it marks with `release-note-none`.
  - For a major or minor release, start from the `.0` tag of the previous minor release: `./hack/releasing/check_feature_gate_notes.py --start v0.x.0 --end upstream/main`.
  - For a patch release, start from the previous patch tag: `./hack/releasing/check_feature_gate_notes.py --start v0.x.y --end upstream/release-0.x`.
- [ ] Verify that the changelog in this issue is up-to-date by running `/sync-release-notes` (or locally `GITHUB_USER=<your-user> ./hack/releasing/sync-notes.sh $VERSION`). <!-- step:sync-release-notes -->
- [ ] (Optional) For major and minor releases, run ChatOps command `/create-release-candidate` on this issue to publish a pre-release build for community testing. <!-- step:create-release-candidate -->
- [ ] [OWNERS](https://github.com/kubernetes-sigs/kueue/blob/main/OWNERS) must LGTM the release proposal.
  At least two for minor or major releases. At least one for a patch release.
- [ ] For major or minor releases (`v$MAJ.$MIN.0`), use the `/create-release-branch` ChatOps command to create a new release branch. <!-- step:create-release-branch -->
- [ ] Update the release branch:
  - [ ] Run `GITHUB_USER=<your-user> ./hack/releasing/prepare_pull.sh --target release $VERSION` locally. <!-- step:prepare-pull-release -->
  - [ ] Wait for this PR to merge <!-- PREPARE_PULL_RELEASE --> <!-- example #211 -->
- [ ] Run ChatOps command `/tag-release` on this issue. This will: <!-- step:tag-release -->
  - Extract the changelog from the issue description.
  - Create the release tag at the tip of the release branch.
  - Push the tag upstream (triggers Prow to build and publish staging container image: `us-central1-docker.pkg.dev/k8s-staging-images/kueue/kueue:$VERSION`).
- [ ] Use `/wait-for-images` to await for the staging images. <!-- step:wait-for-images -->
- [ ] Create the draft release and promote images and Helm Charts to production (the two steps below are independent and can run in parallel):
  - [ ] Run ChatOps command `/create-draft-release` on this issue. This will: <!-- step:create-draft-release -->
    - Extract the changelog from the issue description.
    - Create the draft release pointing out to the created tag.
    - Write the change log into the draft release.
    - Generate the artifacts in the `release-artifacts` folder.
    - Upload the files in the `release-artifacts` folder to the draft release.
    - Generate openvex data.
    - Generate the SBOM and add it to the release.
  - [ ] Promote images and Helm Charts to production: <!-- step:wait-for-prod-images -->
    - [ ] Run `GITHUB_USER=<your-user> ./hack/releasing/promote_pull.sh $VERSION` to submit the promotion PR <!-- step:promote-pull -->
    - [ ] Wait for the PR to be merged <!-- K8S_IO_PULL --> <!-- example kubernetes/k8s.io#7899 -->
    - [ ] Use `/wait-for-prod-images` to verify that the promoted images are available. <!-- step:wait-for-prod-images -->
- [ ] Use `/publish-release` to publish the release prepared at the [GitHub releases page](https://github.com/kubernetes-sigs/kueue/releases). <!-- step:publish-release -->
      Link: <!-- RELEASE_LINK --> <!-- example https://github.com/kubernetes-sigs/kueue/releases/tag/v0.1.0 -->
- [ ] For the latest published release, run ChatOps command `/update-krew-index` on this issue to submit the krew plugin release. <!-- step:update-krew-index -->
- [ ] Update the `main` branch :
  - [ ] Run `GITHUB_USER=<your-user> ./hack/releasing/prepare_pull.sh --target main $VERSION` locally. <!-- step:prepare-pull-main -->
    - *Note: The script automatically detects if a newer version is already out and skips version updates if so. Specifying `--skip-version-updates` is not necessary in a default workflow.*
    - *Note: Versioned docs are handled automatically during releases -- major, minor, and patch: the
    `main`-update PR from `prepare_pull.sh` runs `hack/releasing/snapshot-docs.py`, which
    freezes the release's docs into `site/content/<locale>/v$MAJ.$MIN/docs`, adds it to the
    version dropdown, and prunes old snapshots. Patch releases re-freeze the existing snapshot
    to the new patch version (e.g. v0.17.7 -> v0.17.8). No Netlify/DNS steps are required. Just
    confirm the snapshot dirs and the `[[params.versions]]` entry are present in that PR.*
  - [ ] Wait for this PR to merge <!-- PREPARE_PULL_MAIN --> <!-- example #214 -->
  - [ ] For patch release, cherry-pick the pull request onto the `website` branch.
- [ ] For major and minor releases, use `/merge-main-into-website` to merge the `main` branch into the `website` branch to publish the updated documentation. <!-- step:merge-main-into-website -->
- [ ] Send an announcement email to `sig-scheduling@kubernetes.io` and `wg-batch@kubernetes.io` with the subject `[ANNOUNCE] kueue $VERSION is released`.   <!--Link: example https://groups.google.com/a/kubernetes.io/g/wg-batch/c/-gZOrSnwDV4 -->
- [ ] For a major or minor release, prepare the repo for the next version:
  - [ ] Run the ChatOps command `/create-devel-tag` on this issue. This will: <!-- step:create-devel-tag -->
        create and push an unannotated `_devel` tag
        (`v$MAJ.$(($MIN+1)).0-devel`) on `main`, so that development builds
        from the `main` branch have a meaningful version number.
  - [ ] Create a milestone for the next minor release and update prow to set it automatically for new PRs:
    - [ ] Run the ChatOps command `/create-milestone` on this issue to create the `v$MAJ.$(($MIN+1))` milestone. <!-- step:create-milestone -->
    - [ ] Run `GITHUB_USER=<your-user> ./hack/releasing/milestone_pull.sh $VERSION` to submit the `milestone_applier` PR. <!-- step:milestone-pull -->
    - [ ] Wait for this PR to merge <!-- MILESTONE_PULL --> <!-- example https://github.com/kubernetes/test-infra/pull/30222 -->
  - [ ] Create the presubmits and periodic jobs for the next patch release, and remove the CI jobs for testing the unsupported branch:
    - [ ] Run `GITHUB_USER=<your-user> ./hack/releasing/ci_pull.sh $VERSION` locally. <!-- step:ci-pull -->
    - [ ] Wait for this PR to merge <!-- CI_PULL --> <!-- example https://github.com/kubernetes/test-infra/pull/37948 -->
- [ ] Run the ChatOps command `/unpin-release-issue` on this issue, then close it. <!-- step:unpin-release-issue -->


## Changelog

<!-- release-changelog-start -->
```markdown
Describe changes since the last release here.
```
<!-- release-changelog-end -->
