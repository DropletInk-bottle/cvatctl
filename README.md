# cvatctl

Back up and restore a Docker Compose installation of CVAT from a single controller. Install `cvatctl` on machine A. A opens separate connections to the CVAT host and the backup directory, so B and C only need to be reachable from A.

## Build

Use the Go toolchain specified in `go.mod`. Run `go install .` in this directory to install the command in your Go binary directory, or run `go run . --help` directly.

The CVAT host needs Docker, Compose v2 or later, and access to the `ubuntu:24.04` helper image. The CLI uses the Docker context selected on that host. For SSH endpoints, A uses its system OpenSSH client and existing SSH configuration. Remote CVAT hosts need a POSIX shell. Remote backup storage needs the SFTP subsystem and permission to create and rename directories.

## Examples

| CVAT host | Backup storage | Command on A |
|---|---|---|
| B | C | `cvatctl backup --cvat-host B --to ssh://C/backups/run-001 --restart` |
| A | B | `cvatctl backup --to ssh://B/backups/run-001` |
| B | A | `cvatctl backup --cvat-host B --to ./backups/run-001` |
| A | A | `cvatctl backup --to ./backups/run-001` |

Use `--from` to restore a backup to a deployment whose containers and volumes already exist. The following command shows the selected target volumes and asks for confirmation. Use `--yes` for unattended restore.

```sh
cvatctl restore --from ssh://C/backups/run-001 --cvat-host B --restart
```

Local paths are relative to the controller’s working directory. Remote paths are absolute. The shorthand `vault:/backups/run-001` also works. On Windows, use `ssh://B/...` for a single-letter alias, since `B:/...` denotes a local drive.

To specify the SSH username explicitly, use `user@host` for `--cvat-host` and `user@host:/absolute/path` for `--to` or `--from`. Omit the `ssh://` prefix in this form. This example stores the backup on the CVAT host itself:

```sh
cvatctl backup --cvat-host username@192.0.2.10 --to username@192.0.2.10:/backups/run-001
```

## SSH passwords

For a password login, first connect with `ssh username@192.0.2.10` and verify the server fingerprint so its key is saved in `~/.ssh/known_hosts`. Exit that session and run the backup from an interactive terminal on the controller.

```sh
cvatctl backup --ssh-password --cvat-host username@192.0.2.10 --to ./backups/run-001 --restart
```

Backup and restore both accept `--ssh-password`. Enter the password at the hidden prompt. The flag applies to all remote endpoints. Use the same `user@host` spelling for CVAT and storage to share one login.

This mode uses `ssh -G` to resolve the username, hostname and port, then connects directly using SSH password authentication. It requires the server key in `~/.ssh/known_hosts`. Omit the flag for normal OpenSSH behavior, including SSH keys, jump hosts and custom SSH configuration.

## Compose discovery and restart

The tool inspects the project, working-directory, and ordered config-file labels on existing containers, including stopped containers. You can run it from any directory. Use `--project` when more than one CVAT deployment exists. To override the discovered configuration, supply paths on the CVAT host. Relative `-f` paths resolve from the project directory.

```sh
cvatctl backup --cvat-host B --to ssh://C/backups/run-002 --project cvat \
  --project-directory /srv/cvat -f docker-compose.yml -f overrides/prod.yml
```

Keep the Compose deployment and its volume mounts fixed during a backup or restore. The tool resolves the archive targets once, then records the running containers immediately before shutdown.

Both commands stop the selected Compose project. By default it stays stopped. Pass `--restart` to resume the exact containers that were running before shutdown, in dependency order, after the operation succeeds. A stopped replica or fully stopped deployment stays stopped.

## Backup contents and recovery

Each new backup directory contains `cvat_db.tar.gz`, `cvat_data.tar.gz`, `cvat_events_db.tar.gz`, and `manifest.json`. The three archives cover PostgreSQL, CVAT media, and ClickHouse in the named Docker volumes at the paths in the [CVAT backup guide](https://docs.cvat.ai/docs/administration/community/advanced/backup_guide/). Keep Compose files, environment configuration, Django keys, external storage, and any other application-specific volumes separately.

The controller streams compressed bytes between endpoints. Backup writes a private sibling directory first and publishes the destination after all three archives and the manifest have been written. Choose a new destination for each run.

Restore requires a cvatctl manifest and matching Docker image IDs for the three services. Use backups from a trusted source. The tool checks the transferred byte counts and SHA-256 digests against the manifest as it stages the compressed archives in a temporary Docker volume **on the CVAT host**. Allow disk space there for all three compressed archives. After staging, it stops Compose and uses GNU tar to extract each archive into its cleared target volume, preserving numeric ownership, permissions, and links. GNU tar reports archive format errors during extraction.

If extraction fails, resolve the reported error and rerun the entire restore before starting CVAT. Since the retry starts from a stopped project, bring the desired services back afterward. A controller crash can leave a `cvatctl-lock-<project>` container and staging volume behind. After verifying that the operation and its helper have ended, remove that lock with `docker rm -v cvatctl-lock-<project>` on the CVAT host.

## Tests

Run `go test ./...` and `go vet ./...`. On Linux with Docker, build the binary and run `bash test/integration.sh /absolute/path/to/cvatctl`. The script creates and removes a disposable Compose project. To exercise all four transport routes, set `CVATCTL_TEST_CVAT_HOST` and `CVATCTL_TEST_STORAGE_HOST` to test SSH aliases that reach the same fixture machine and account.
