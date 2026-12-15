# Deploying the NavListen website on Junia

The public site is <https://navlisten.com/>. It is a generated Vue 3 site
served directly by Apache httpd. For routine releases, run `make deploy`
from `web/`. Junia fetches the exact pushed commit into
`/var/db/navlistenbuild/navlistener-software`, installs the lockfile with
`npm ci`, audits it, runs the full test and semantic static-export checks, and
copies the generated files locally into `/usr/local/www`.

Use `make deploy-dry` to review the commits and file summary first. Both modes
lock the checkout and require a clean `main` branch at or behind the approved
commit. Local commits and divergence stop the operation. The build uses a
temporary export of the selected commit after a second clean checkout and
revision check. Local output and untracked files are excluded.

## Ownership and data boundary

```text
/var/db/navlistenbuild/               navlistenbuild:navlistenbuild 0700
└── navlistener-software/             private checkout
/usr/local/www/navlistener/           daybreak2026:navlistener 0755
└── web/                              navlistenbuild:navlistener 0755
    └── assets/boards/                navlistenbuild:navlistener 2775
        ├── manifest.json             generated from Git
        └── *.png, *.jpg              production media, preserved
```

The website mirror excludes the published PNG and JPEG board previews and
their digest sidecars. The tracked manifest is updated with the site build.
The setgid directory lets the independent media publisher and the deployment
account share this narrow path without giving the media account ownership of
the generated website.

## Administrative entry point

Remove the previous privilege grant for the checkout wrapper before enabling
deployments. Audit the build account's effective grants, group membership and
ACLs first. Do not enable deployment while it can gain administrator privileges
or write the helper, its ancestors or the service commands. The helper also
refuses a build account with permission to launch a root shell.
From an administrator-controlled copy of the reviewed release,
install the helper in a root-owned directory with no build-account write access.
Never install it from the build account's working tree.

```sh
install -o root -g wheel -m 0555 web/deploy/freebsd/navlisten-deploy /usr/local/sbin/navlisten-deploy
```

Restrict the existing deployment account's privilege rule to the command
`/usr/local/sbin/navlisten-deploy ^(--check )?[0-9a-f]{40}$` and validate the
policy with `visudo -c`. Check ownership and ACLs of the installed copy and
its ancestors. Only the installed helper invokes the service configuration
check. It runs the checkout wrapper, Git, build and mirror as `navlistenbuild`.
Review and reinstall helper updates separately.

## First conversion

Keep the existing media account and group. Create a locked local build
account without SSH keys or sudo privileges. Its login home stays empty.
The helper sets `HOME` to a private workspace for the build and package cache.

```sh
pw groupadd -n navlistenbuild
pw useradd -n navlistenbuild -g navlistenbuild -G navlistener \
    -d /var/empty -s /usr/sbin/nologin -w no -c "NavListen website build"
pw lock navlistenbuild
install -d -o navlistenbuild -g navlistenbuild -m 0700 /var/db/navlistenbuild
sudo -u navlistenbuild env -i HOME=/var/db/navlistenbuild \
    PATH=/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin \
    git -c safe.directory=/git/apps/navlistener-software clone --no-local --single-branch --branch main \
    /git/apps/navlistener-software \
    /var/db/navlistenbuild/navlistener-software
```

Before changing ownership, archive the current document root and record
the media checksums. Verify the directory owners, resolve each path and
check for links. Transfer only the generated files and directories under
`web/`, including the directory itself, to `navlistenbuild:navlistener`.
Keep the parent directory, backups, media files and their digests intact.
Restore mode `2775` on the board directory. Verify the dry run, then check
the media checksums after the first release. Every release checks the count.
