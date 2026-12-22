# J. KEPs

MR-J1 and MR-J5 have no entry here: [kep-writing](../../kep-writing/SKILL.md) covers them.

### MR-J2 Minimal Alpha, yes-or-no graduation criteria

Follow [kep-writing][kep-writing] rules 7 and 9. In addition, write each graduation
criterion as a one-line bullet that can be answered yes or no, and turn every deferred
question into a Beta criterion ("re-evaluate X based on feedback").

### MR-J3 Decide every feature combination, and reject the unsupported ones

List the interactions as [kep-writing][kep-writing] rule 10 says, and check at least TAS,
MultiKueue, Fair Sharing, WaitForPodsReady, ProvisioningRequest, elastic jobs, partial
admission and DRA. For each combination, define and test the behaviour, reject it in
validation, or ship it as a documented limitation with a workaround in Risks or
Drawbacks; never fall back silently or only warn. Before Beta (on by default), settle the
combinations with the other default-on features in its area this way. Say what the user
sees for every rejection. This applies to the code as well as the KEP.

### MR-J4 [simple] Keep `kep.yaml` current

Update `kep.yaml` as [kep-writing][kep-writing] says before you push. In addition, leave
later stages empty, and list every reviewer so far.

### MR-J6 Check every claim about today's behaviour against main

Before a KEP or PR states how Kueue, Kubernetes or another controller behaves today,
check it on `main` with a test or a run, and name the source. Drop claims a merged PR has
made stale. A design built on a wrong premise looks right in review and fails in code.

[kep-writing]: ../../kep-writing/SKILL.md
