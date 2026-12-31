# JuiceFS on Koishi

The `koishi-files` volume stores encrypted blocks in R2 and metadata in
the `juicefs` database on Aiven for PostgreSQL. Deploy JuiceFS before
deploying OpenList separately.

The CSI driver, configuration, credentials and format job run in `juicefs-system`.
Both static PVs share the `koishi-files` volume and reference the
`juicefs-files` Secret in `juicefs-system`:

- [k8s.volume.juicefs-files.yaml](k8s.volume.juicefs-files.yaml) binds to `default/juicefs-files` (used by OpenList at `/mnt/juicefs-files`).
- [k8s.volume.ckprod-common.yaml](k8s.volume.ckprod-common.yaml) binds to `ck-prod/ckprod-common` (used by `upserver` in `ck-prod`).

## Configuration

[k8s.secret.yaml](k8s.secret.yaml) defines the namespace and three Secrets.
Set the volume name, PostgreSQL connection limits and mount region in
`juicefs-files`. The format job reads the same name and metadata URL from
that Secret. Set the R2 bucket URL and `TRASH_DAYS` in `juicefs-format`.
The format job applies the retention setting when creating a new volume.

The CSI mount uses `AWS_REGION=auto`. The format job uses the JuiceFS
default `us-east-1`, which [R2 accepts as an alias for `auto`](https://developers.cloudflare.com/r2/api/s3/api/#bucket-region).

Create an Aiven PostgreSQL service and an empty database named `juicefs`.
Use a database user that owns the database and can create tables and
indexes. In the Aiven console, copy the service URI and download the
[project CA certificate](https://aiven.io/docs/platform/concepts/tls-ssl-certificates).

Create a private, empty R2 Standard bucket named `koishi-juicefs` and
scope an Object Read & Write token to the bucket. Use the default R2
endpoint.

Each node that mounts JuiceFS stores its read cache locally in
`/var/jfsCache`. The 10 GiB cache target requires no advance reservation.
JuiceFS evicts cached blocks as free space runs low. The static PV's
1 TiB capacity is used for PVC binding.

Create these three Vaultwarden items in the `DevOps/Koishi` collection
of the `Default` organization.

| Item                           | Field or attachment | Value                                                                     |
|--------------------------------|---------------------|---------------------------------------------------------------------------|
| `aiven.koishi.pg-juicefs`      | `service-uri`       | `postgres://USER:PASSWORD@HOST:PORT/juicefs` with URL-encoded credentials |
| `aiven.koishi.pg-juicefs`      | `ca.pem`            | Aiven project CA certificate attachment                                   |
| `cloudflare.r2`                | `account-id`        | Cloudflare account ID                                                     |
| `cloudflare.r2.koishi-juicefs` | `access-key`        | R2 access key ID                                                          |
| `cloudflare.r2.koishi-juicefs` | `secret-key`        | R2 secret access key                                                      |
| `koishi-juicefs`               | `rsa-passphrase`    | Separate random hex passphrase                                            |
| `koishi-juicefs`               | `juicefs.pem`       | Encrypted RSA private key attachment                                      |

Use the Aiven hostname and port from the service URI. Change the scheme
to `postgres://` if needed and replace the database name with `juicefs`.
You can keep Aiven's `?sslmode=require` suffix. The deployment replaces
the URI query with `sslmode=verify-full`, the CA path and connection
limits of five open and two idle connections per JuiceFS client.

Generate the key in a private directory and enter the stored passphrase
when prompted. Keep an independent recovery copy of the key and passphrase.

```sh
openssl genrsa -aes256 -out juicefs.pem 4096
```

## Deploy

Run `./deploy.sh` here with the Koishi kubectl context, Helm, Tacet and
`my-k8s-deploy` available.
The [Aiven free tier](https://aiven.io/docs/products/postgresql/concepts/pg-free-tier)
has 1 GB of disk space and may shut down an inactive service. Check
database usage and test directory browsing and small-file uploads
through OpenList before moving important data.

The script installs CSI 0.34.0, initializes the volume with JuiceFS 1.4.2,
checks the bucket and encryption settings, and waits for the PVC to bind
before rolling out OpenList. The format job uses `--no-update`.
For R2 credential rotation, update the existing volume with
`juicefs config` as well as the Vaultwarden item.

In OpenList administration add a **Local** storage with mount path
`/juicefs` and root folder `/mnt/juicefs`. Upload and download a test file
to verify access. A fresh JuiceFS 1.4.2 volume has a writable root directory
with mode `0777`.

This trial has no scheduled backups. The PV sets `backup-meta=0` due to
the [R2 listing limitations](https://juicefs.com/docs/community/reference/how_to_set_up_object_storage/#cloudflare-r2).
