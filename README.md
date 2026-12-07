# timmy

Build and run Linux containers on macOS, Windows, and Linux from a single executable. BuildKit and the Linux guest are embedded. The commands follow Apple's [`container`](https://github.com/apple/container) CLI.

## Quick start

Install from this checkout with Go 1.26 or newer and put your Go bin directory on `PATH`.

```sh
go install .
timmy run --rm -it alpine
```

From an app directory containing a `Dockerfile` or `Containerfile`, build and run the image.

```sh
timmy build --tag myapp:dev
timmy run --rm myapp:dev
```

Builds, runs, and pulls default to `linux/arm64`. Use `--arch amd64` or `--platform linux/amd64` for AMD64. Containers run in the foreground and are removed on exit.

A container shares the host's `localhost`, as one with the host's network does in Docker, for TCP and UDP, over `127.0.0.1` and `::1`. It reaches a server on port 4242 of the host at `http://localhost:4242`, and what it listens on is on the host's `localhost` at the same port, within about a second, also where it listens on its own loopback only. A port belongs to the side that listens on it: where both do, each side reaches its own, and a port that neither has is refused. For UDP the host has the ports that a program chose itself (below 32768).

```sh
timmy run --rm myapp:dev                   # its server on port 3000 is http://localhost:3000 on the host
timmy run --rm -p 8080:80 nginx            # port 80 as http://localhost:8080, on all of the host's addresses
timmy run --rm --network private myapp:dev # a localhost of its own
```

`--publish` gives a container's port another port, or all addresses of the host. A port below 1024 that the host does not let timmy open stays the container's: publish it at another. `--network private` gives the container a `localhost` of its own: the host reaches only its published ports, and it reaches the host's loopback by a name that `--add-host NAME:host-gateway` gives it.

Behind a company's proxy, builds and containers use the host's proxy servers: the host's `http_proxy`, `https_proxy`, `ftp_proxy`, and `all_proxy`, or where it sets none, the proxy servers of macOS's or Windows' network settings (an automatic configuration, PAC, is not read). Containers get them as variables in lower and upper case, below the image's and `--env`'s, and builds as BuildKit's predefined arguments, which images do not keep. A proxy on the host's loopback is reached at the host's address, and `no_proxy` adds the guest's and the host's addresses, and for a service of `compose run` the names of the other services, to the host's list. BuildKit also trusts the certificate authorities that the host trusts, such as a company's root for a proxy that inspects TLS, when it pulls images and fetches files: macOS's keychains, Windows' certificate stores, or on Linux the files that `SSL_CERT_FILE` and `SSL_CERT_DIR` name or the distribution's bundle. `RUN` instructions trust them too. While a step runs, those that the image's bundle lacks are at its end (`/etc/ssl/certs/ca-certificates.crt`, or another distribution's bundle), and `NODE_EXTRA_CA_CERTS` names the bundle for Node.js unless the image sets it. Then they come out again: the bundle gets its content and time back, so the step's layer does not have it, and a copy of it that the step made, under a name with `.crt`, `.pem`, `.cer`, `cert`, or `bundle`, such as one for a `scratch` stage, loses them too. A step that remakes the bundle, with `update-ca-certificates` or by installing `ca-certificates`, has the image's alone for the rest of that step. Java's keystore and Python's `certifi` have roots of their own and get none. `timmy build --no-host-certificates` keeps them out of `RUN` steps. Containers of `run` and `compose` keep their images' own certificates.

`--volume` and `--mount` mount a host directory or a named volume into the container, and `--tmpfs` a file system in memory. `--read-only` keeps the container from changing the files of its image, except below the volumes that the image declares. Each of those starts as a copy in memory of the image's files there. `--init` starts the command under tini, which passes signals on to it and reaps the processes that end. `--hostname` names the container, and `--add-host` adds a name to its `/etc/hosts`, where `host-gateway` is the host.

```sh
timmy run --rm --read-only --tmpfs /tmp --mount type=bind,source=.,target=/src,readonly alpine ls /src
timmy run --rm --init --add-host api:host-gateway myapp:dev
```

## Images

`timmy image` manages the local images. `timmy i` is short for it.

```sh
timmy image pull alpine
timmy image list
timmy image inspect alpine
timmy image tag alpine registry.example.com/team/base:v1
timmy image delete alpine
```

`image list --verbose` adds the platforms, age and size of each image, and `--format json` prints everything. `image inspect` prints that and the configuration of each platform that is here as JSON. `image delete` takes names, digests and IDs, or `--all`. It frees what no other image uses.

To publish a multi-platform image, use a registry and repository you can write to.

```sh
timmy registry login registry.example.com --username USERNAME
timmy build --platform linux/arm64,linux/amd64 --tag registry.example.com/team/myapp:dev --push
timmy image push registry.example.com/team/base:v1
```

The registry credentials are the ones of Docker, in `~/.docker` or `DOCKER_CONFIG`. `timmy registry logout registry.example.com` removes them. For offline transfer, save and load a local image.

```sh
timmy image save --output myapp.tar myapp:dev
timmy image load --input myapp.tar
```

Use `timmy COMMAND --help` for the options. Set `TIMMY_HOME` to change the local storage directory from `~/.timmy`.

## Volumes

A named volume keeps data from one container to the next. It is a directory below `volumes` in the storage directory, made by `volume create` or by the first container that mounts it, and it stays until it is deleted. `timmy v` is short for `timmy volume`.

```sh
timmy volume create data
timmy run --rm -v data:/var/lib/data alpine touch /var/lib/data/file
timmy volume list
timmy volume inspect data
timmy volume delete data
```

As in Docker, a container that mounts an empty volume first fills it with what the image has at that path. Those files keep their owners for as long as `timmy` runs, as the files that a container gives an owner do. `-v data:/path:nocopy`, `--mount type=volume,…,volume-nocopy` and `nocopy` in a Compose file leave the volume empty.

A mount, of a volume or of a host directory, is a virtio-fs share: the container works on the host's files themselves. What a host program or another container changes shows up within a second. File locks hold among the processes of one container, not between containers. FIFOs and Unix sockets that a container makes in a mount work for its own processes, and the host has an empty file for each until the last container that uses the directory has stopped.

`volume delete` takes names or `--all`, and `volume prune` deletes every volume that no running container uses. Neither deletes a volume while a container uses it.

## Compose

`timmy compose run` runs the services of a Compose file in the foreground, each in a guest of its own, and prints their output with the name of the service. It builds or pulls the images that are missing first.

```sh
timmy compose run
timmy compose run --build web
timmy compose run --exit-code-from tests
```

Press Ctrl-C to stop the services. Each gets its `stop_signal` and its `stop_grace_period`, by default ten seconds, to exit. Press Ctrl-C again to end at once.

`compose build`, `compose pull` and `compose images` build, pull and list the images of the services. `compose config` prints the Compose file as it is used. The files, `.env` and the options `--file`, `--project-name`, `--env-file` and `--profile` work as in Docker Compose.

The services of a project are on a network of their own, as in Docker Compose. A service reaches another by its name, on any port, over TCP and UDP, and each has an address of its own, so several can use the same port. The host reaches a service through the ports that it publishes with `ports`, and nothing else of the project. A service reaches the host's loopback by a name that it gives it with `extra_hosts`, such as `host.docker.internal:host-gateway`. A service with `network_mode: host` is not on the project's network: it shares the host's `localhost`, as a container of `run` does.

```yaml
services:
  db:
    image: postgres:17
    environment:
      POSTGRES_PASSWORD: example
    volumes:
      - data:/var/lib/postgresql/data
  app:
    build: .
    depends_on: [db]
    restart: on-failure
    environment:
      DATABASE_URL: postgres://postgres:example@db:5432/postgres
    ports:
      - "8080:8080"
volumes:
  data:
```

A service finds its `configs` and `secrets` as files that it can read but not change: a config at `/NAME` and a secret at `/run/secrets/NAME`, unless it names another `target`.

```yaml
services:
  app:
    build: .
    configs:
      - source: settings
        target: /etc/app/settings.ini
    secrets:
      - token
configs:
  settings:
    content: |
      debug=${DEBUG:-false}
secrets:
  token:
    environment: API_TOKEN
```

One with `content`, or with the value of a variable named by `environment`, belongs to the user of the container and can be read by all, unless the service gives it a `uid`, `gid` or `mode`. It is kept in memory and never written to a disk. One from a `file` is mounted from the host and keeps the mode that it has there. Variables are replaced in `content` as in the rest of the Compose file, and `$$` is a dollar sign.

What differs from Docker Compose:

- There is no detached mode, and no command to list, stop or enter the services of a running project.
- A project has one network. `networks` and their options are not read, but for the aliases that a service has there, which are names of the service.
- Health checks do not run. A service that waits for another to be healthy starts as soon as that one has started.
- Each service runs once: `scale` and `deploy` are ignored, as are `privileged`, `cap_add`, `devices` and a `network_mode` other than `host`.
- A config or secret that is `external` or has a driver is an error, and the `secrets` of a build are ignored.

`init`, `read_only` and `tmpfs` work as `--init`, `--read-only` and `--tmpfs` of `run` do, and so does a volume of type `tmpfs`. A volume without a source is part of the container's own file system. When the service is `read_only`, it is a copy in memory of the image's files there, which the service can change.

Named volumes are [volumes](#volumes) named after the project and the volume, such as `myapp_data`. On the host their files belong to you. The owner that a container gives a file holds for as long as `timmy` runs: an image that takes ownership of its data directory when it starts, as `postgres` does, keeps its data in a volume, and takes ownership again the next time.

## Development

Timmy mounts its own Alpine guest on the kernel embedded by Roomette. Timmy pulls OCI images, BuildKit builds them, and `crun` starts their processes. Roomette’s kernel picks the guest CPU from each program’s ELF header, so `linux/arm64` and `linux/amd64` images run on its AArch64 and x86-64 CPUs without an emulator in the guest. x86-64 programs run up to the x86-64-v3 level (AVX2), and on a host whose processor has AVX-512 up to x86-64-v4. arm64 programs may use SVE.

Run `task roomette:local` to build `./timmy` with the Roomette module in your Go workspace. For a new workspace, put the checkout in `../roomette`. The local Go workspace also applies to `go build` and `go test`. Use `task roomette:download` to update and build the published module, or `GOWORK=off` for an individual command.

Set `ROOMETTE_KERNEL` to load a specific kernel file, `ROOMETTE_DIR` to load it from a Roomette checkout, or `ROOMETTE_DISTRO` to supply a guest root disk: an image as it is, or one compressed as `internal/guest/build.sh` makes it.

To embed the CLI, import `github.com/adrianliechti/timmy/cli` and call `(cli.Command{Name: "mytool container"}).Run(ctx, args)`.

Run `go test ./...` for unit tests, or set `TIMMY_TEST_GUEST=1` to include guest tests. `task guest:build` rebuilds the embedded guest with Docker from `internal/guest/Dockerfile` and records its checksum, which `go test` checks. The Alpine image, its packages, the Debian tools and the releases of BuildKit and crun are pinned, so a rebuild makes the same image. Alpine keeps only the latest version of a package, so once one is updated the build fails until the Dockerfile names the new versions.
