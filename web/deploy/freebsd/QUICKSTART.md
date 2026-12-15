# Deploying the NavListen website on Junia

The public site is <https://navlisten.com/>. It is a generated Vue 3 site
served directly by Apache httpd. Routine releases run from `web/` with
`make deploy`: Junia fetches the exact pushed commit into
`/home/daybreak2026/Git/apps/navlistener-software`, installs the lockfile with
`npm ci`, audits it, runs the full test and semantic static-export checks, and
copies the generated files locally into `/usr/local/www`.

Use `make deploy-dry` to review the commits and file summary first. Both modes
lock the checkout and require a clean `main` branch at or behind the approved
commit. Local commits and divergence stop the operation. The build uses a
temporary export of the selected commit after a second clean checkout and
revision check. Local output and untracked files are excluded.

## Ownership and data boundary

```text
/home/daybreak2026/Git/apps/navlistener-software/  daybreak2026:daybreak2026
/usr/local/www/navlistener/                       daybreak2026:navlistener
└── web/                                          daybreak2026:navlistener
    └── assets/boards/                            daybreak2026:navlistener 2775
        ├── manifest.json                         generated from Git
        └── *.png, *.jpg                          production media, preserved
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
check. It runs the checkout wrapper, Git, build and mirror as `daybreak2026`.
Review and reinstall helper updates separately.

## First conversion

```sh
pw groupadd -n navlistener
pw useradd -n navlistener -g navlistener \
    -d /usr/local/www/navlistener -s /usr/sbin/nologin \
    -c "NavListen static media"
pw groupmod navlistener -m ptudor,daybreak2026

install -d -o daybreak2026 -g daybreak2026 -m 0755 \
    /home/daybreak2026/Git /home/daybreak2026/Git/apps
sudo -u daybreak2026 env HOME=/home/daybreak2026 \
    git -c safe.directory=/git/apps/navlistener-software clone \
    /git/apps/navlistener-software \
    /home/daybreak2026/Git/apps/navlistener-software

chown -R daybreak2026:navlistener /usr/local/www/navlistener
chown -R navlistener:navlistener \
    /usr/local/www/navlistener/web/assets/boards
chown daybreak2026:navlistener \
    /usr/local/www/navlistener/web/assets/boards
chmod 2775 /usr/local/www/navlistener/web/assets/boards
```

Before the first deployment, archive the current document root and record the
board-media file count. The deployment script verifies the count again after
every release.
