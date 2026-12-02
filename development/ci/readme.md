# CI on hub

One persistent Ubuntu 24.04 VM runs eight organization-level GitHub runners for
`madebyentropy/tnl`. The site stays hosted. There is no runner controller.

```text
hub: Tailscale, DNS, Immich
  |
  +-- hub-tnl-ci: 14 vCPUs, 20 GiB RAM, 200 GiB disk
        +-- eight runners, separate users and work directories
        +-- shared Docker daemon, inside the VM
```

The VM shares hub's CPU with lower scheduling priority. Each runner starts with
`GOMAXPROCS=2` and `GOFLAGS=-p=2` to limit competing builds. Eight runners provide
eight job slots, not eight machines' worth of compute.

## trust boundary

Jobs have root and Docker access **inside the VM**. They share its operating
system, Docker daemon, and persistent state. Separate users prevent accidental
tool-install collisions; they do not isolate hostile jobs. Do not admit outside
contributions or use this pool for another repository. Rebuild the VM after a
suspected compromise; deleting a workspace is not recovery.

Release workflows, macOS tests, and cloud-authenticated tests stay explicitly
hosted. Never expose deployment, publishing, signing, or host credentials here.

The host firewall blocks guest access to host services, private IPv4 ranges,
tailnet addresses, link-local metadata, other host networks, and all guest IPv6.
Traffic may leave only through the physical uplink. The home public IPv4 is
blocked too, to prevent access through router port forwards. Update that address
if it changes. Public internet services remain reachable, including services
deliberately exposed publicly.

The VM has no shared host directories, Docker socket, Tailscale identity, inbound
port forwards, or network-accessible administration. Use the QEMU guest agent
from the host. Only host administrators can use that management channel.

## one-time setup

Keep `CI_RUNNER` unset until verification is complete.

Check the routing and firewall fixtures locally:

```sh
mise exec -- task ci:test
mise exec -- task ci:test:firewall
```

The firewall fixture runs in a disposable Docker container with network
administration privileges, no host network, and no shared host directories.
It does not test libvirt or hub's existing Docker/Tailscale rule ordering;
those still require the real-host checks below.

1. Enable VT-x in hub's BIOS and verify `/dev/kvm`.
2. In the organization's Actions settings, create runner group `hub-ci`.
   Select **only** `madebyentropy/tnl` and permit that public repository.
3. Set the public repository's fork-workflow policy to require approval from
   **all external contributors**, not just first-time contributors. Do not
   approve outside work for this pool. The workflow expressions also send fork
   PRs to hosted runners, but PR-controlled YAML is not an access boundary.
4. Review this directory, then copy it to hub. Run on hub, supplying the current
   home public IPv4 from your router:

   ```sh
   sudo bash provision.sh HOME_PUBLIC_IPV4
   ```

   This installs libvirt/QEMU packages, two scoped nftables tables, boot units,
   and a VM under `/mnt/nvme/tnl-ci`. It does not alter existing disks or Docker
   configuration. It refuses to overwrite an existing CI setup. The cloud image
   is downloaded over HTTPS and checked against Ubuntu's SHA-256 manifest.

5. Once the guest agent responds, wait for installation and inspect the result:

   ```sh
   sudo /usr/local/libexec/tnl-ci/guest-exec /usr/bin/cloud-init status --wait
   sudo /usr/local/libexec/tnl-ci/guest-exec /usr/bin/test -f /var/lib/tnl-ci-ready
   sudo bash verify.sh
   ```

6. Create a short-lived **organization runner registration token** in GitHub's
   organization Actions settings. Never put a personal token into the VM.
   Authenticate sudo first, then transfer the registration token on stdin:

   ```sh
   sudo -v
   read -r -s -p 'Organization registration token: ' token; printf '\n'
   printf '%s\n' "$token" |
     sudo /usr/local/libexec/tnl-ci/guest-exec --stdin /bin/bash /root/tnl-ci/register.sh
   unset token
   ```

   The eight runner names are `hub-tnl-1` through `hub-tnl-8`, with label
   `tnl-hub`. The initial runner archive is checksum-pinned; automatic runner
   updates remain enabled.

7. Verify group access and all eight runners in GitHub. During a quiet window,
   verify the firewall again after restarting the guest and after a planned
   host reboot. Check that Tailscale, subnet routing, DNS, and Immich still work.
8. Set organization variable `CI_RUNNER=tnl-hub`, visible only to `tnl`.
   Run the setup PR's checks against the pool before merging its workflow
   changes; unchanged workflows on main still use hosted runners. Observe a
   complete CI run, including simultaneous integration jobs. Check queue time,
   memory, disk usage, and total duration; do not relax test deadlines to hide
   overloaded hardware.

Creating groups and registration tokens requires organization runner permissions.
A repository-scoped token is not sufficient. Stop on permission errors; use an
authorized browser session rather than broadening credentials silently.

## hosted fallback

Eligible Linux jobs use `vars.CI_RUNNER`, defaulting to `ubuntu-latest`.
Fork PRs always use hosted runners in the committed workflow. Required job names,
test selectors, matrix coverage, and timeouts are unchanged.

Set the organization variable to `ubuntu-latest` or remove it to return new runs
to hosted runners. A repository-level variable overrides the organization value.
Cancel and rerun existing queued workflows: changing the variable does not move
already queued jobs.

There is **no automatic overflow**. A `runs-on` label array means “all labels,”
not “try these alternatives.” The macOS job, release workflow, and authenticated
DNS/ACME test ignore this variable.

## maintenance

Inspect the VM and its resources from hub:

```sh
sudo virsh -c qemu:///system dominfo hub-tnl-ci
sudo /usr/local/libexec/tnl-ci/guest-exec /usr/bin/free -h
sudo /usr/local/libexec/tnl-ci/guest-exec /usr/bin/df -h /
sudo /usr/local/libexec/tnl-ci/guest-exec /usr/bin/systemctl --failed
```

Switch new CI runs to hosted runners and wait for all eight runners to be idle
before guest OS updates, reboots, or Docker cleanup. Use `guest-exec` to run
commands inside the VM. Never prune Docker on hub. Do not prune even the guest's
Docker while sibling jobs are active; their containers share that daemon.

The firewall unit loads before the VM and before libvirt restores saved guests.
The VM service reloads the scoped rules before each explicit start as well.
Stopping the firewall unit deliberately leaves its rules installed. Do not
enable libvirt domain autostart, flush the host ruleset, or remove the firewall
tables while the VM is running.

To change the blocked home public IP, edit `/etc/tnl-ci/firewall.nft`, check it
with `sudo nft --check --file /etc/tnl-ci/firewall.nft`, then atomically reload
with `sudo systemctl reload tnl-ci-firewall` and rerun verification.

To retire this setup, first switch CI back to hosted runners, drain and remove
the eight organization registrations, then shut down the VM. Removing its disk
is a separate destructive action; do not delete anything else on `/mnt/nvme`.
