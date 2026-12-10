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

Builds, runs, and pulls default to the platform of the host's processor, `linux/arm64` or `linux/amd64`: Roomette runs most of the code of its images as it is, and rewrites every instruction of the other's. A run or a pull of an image that has no variant for the host's platform takes the other's, which runs as well, and says so. Use `--arch amd64` or `--platform linux/amd64` to choose one. Containers run in the foreground and are removed on exit.

A container shares the host's `localhost`, as one with the host's network does in Docker, for TCP and UDP, over `127.0.0.1` and `::1`. It reaches a server on port 4242 of the host at `http://localhost:4242`, and what it listens on is on the host's `localhost` at the same port, within about a second, also where it listens on its own loopback only. A port belongs to the side that listens on it: where both do, each side reaches its own, and a port that neither has is refused. For UDP the host has the ports that a program chose itself (below 32768).

```sh
timmy run --rm myapp:dev                   # its server on port 3000 is http://localhost:3000 on the host
timmy run --rm -p 8080:80 nginx            # port 80 as http://localhost:8080, on all of the host's addresses
timmy run --rm --network private myapp:dev # a localhost of its own
```

`--publish` gives a container's port another port, or all addresses of the host. A port below 1024 that the host does not let timmy open stays the container's: publish it at another. `--network private` gives the container a `localhost` of its own: the host reaches only its published ports, and it reaches the host's loopback by a name that `--add-host NAME:host-gateway` gives it.

Behind a company's proxy, builds and containers use the host's proxy servers: the host's `http_proxy`, `https_proxy`, `ftp_proxy`, and `all_proxy`, or where it sets none, the proxy servers of macOS's or Windows' network settings (an automatic configuration, PAC, is not read). Containers get them as variables in lower and upper case, below the image's and `--env`'s, and builds as BuildKit's predefined arguments, which images do not keep. A proxy on the host's loopback is reached at the host's address, and `no_proxy` adds the guest's and the host's addresses, and for a service of `compose run` the names of the other services, to the host's list. BuildKit also trusts the certificate authorities that the host trusts, such as a company's root for a proxy that inspects TLS, when it pulls images and fetches files: macOS's keychains, Windows' certificate stores, or on Linux the files that `SSL_CERT_FILE` and `SSL_CERT_DIR` name or the distribution's bundle. `RUN` instructions trust them too. While a step runs, those that the image's bundle lacks are at its end (`/etc/ssl/certs/ca-certificates.crt`, or another distribution's bundle), and `NODE_EXTRA_CA_CERTS` names the bundle for Node.js unless the image sets it. Then they come out again: the bundle gets its content and time back, so the step's layer does not have it, and a copy of it that the step made, under a name with `.crt`, `.pem`, `.cer`, `cert`, or `bundle`, such as one for a `scratch` stage, loses them too. A step that remakes the bundle, with `update-ca-certificates` or by installing `ca-certificates`, has the image's alone for the rest of that step. Java's keystore and Python's `certifi` have roots of their own and get none. `timmy build --no-host-certificates` keeps them out of `RUN` steps; the builds of `timmy daemon` (`docker build`, `docker compose build`) always have them. Containers of `run`, `compose` and `timmy daemon` keep their images' own certificates.

`--volume` and `--mount` mount a host directory or a named volume into the container, and `--tmpfs` a file system in memory. `--read-only` keeps the container from changing the files of its image, except below the volumes that the image declares. Each of those starts as a copy in memory of the image's files there. `--init` starts the command under tini, which passes signals on to it and reaps the processes that end. `--hostname` names the container, and `--add-host` adds a name to its `/etc/hosts`, where `host-gateway` is the host.

```sh
timmy run --rm --read-only --tmpfs /tmp --mount type=bind,source=.,target=/src,readonly alpine ls /src
timmy run --rm --init --add-host api:host-gateway myapp:dev
```

## CPUs and memory

Every container and every build has a guest of its own. A container's has 1 CPU and 2 GiB of memory, and a build's half of the host's CPUs, at least 2 and at most 16, and 4 GiB. `--cpus` and `--memory` of `run` and `build` give it others: 1 to 16 CPUs, where a fraction counts as a whole CPU, and 64 MiB to 128 GiB.

```sh
timmy run --rm --cpus 4 --memory 8g myapp:dev
timmy build --cpus 8 --memory 8g --tag myapp:dev
```

Each CPU of a guest is a thread of the host, which sleeps while the guest has nothing for it to do, but CPUs are not free. A guest starts later with each: on a mostly idle 4-core x86-64 Linux host, `timmy run --rm alpine true` took 0.40 s with one CPU, 0.47 s with two and 0.48 s with four. Each CPU translates the code that it runs for itself, and a guest with more CPUs than the host has free waits for them: on that host, busy with other work, `go build -a std` in a container took 480 s with one CPU, 474 s with two and 634 s with four, and with four twice as much of the host's CPU time as with one. A container has one, and `--cpus` gives more to a server whose workers, or a program whose children, should run side by side. A build, of which BuildKit runs as many steps at once as it has CPUs, has half of the host's.

A guest takes the host's memory only for the pages that it uses, and with up to 4 GiB it starts as fast as with less; with 8 GiB, `alpine true` took 0.07 s longer. On Windows, though, all of a guest's memory counts against what the system can commit from the moment the guest starts, used or not: a Compose project of ten services commits 20 GiB. Give such services less with `mem_limit`. On an ARM64 host the x86-64 code of a guest with several CPUs runs on all of them at once, in x86-64's order of memory accesses, which makes the translated code about 30 % larger than with one CPU.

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

The first container of an image unpacks its files once, in a guest of its own that reads them as timmy merges the image's layers, onto a disk that stays in the storage directory. Containers of the image start from that disk and write to a copy-on-write layer of their own, which goes with the container, so several of one image share the disk and none sees what another changes. A later container of `python:3.13-slim` starts in about half the time that unpacking the image for each run took, and the first one a little sooner as well. The disks of the eight images used last are kept, each a little larger than its image unpacked.

Use `timmy COMMAND --help` for the options. Set `TIMMY_HOME` to change the local storage directory from `~/.timmy`.

## Registry mirrors

A mirror stands in for a registry or a single repository when timmy pulls, for example an Artifactory remote repository for Docker Hub. List mirrors in `config.yaml` in the storage directory, or in `TIMMY_MIRRORS` as comma-separated `FROM=TO` pairs, which take precedence.

```yaml
# ~/.timmy/config.yaml
mirrors:
  docker.io: artifacts.example.com/dockerhub
  ghcr.io: artifacts.example.com/ghcr
  postgres: registry.example.org/library/postgres
```

```sh
TIMMY_MIRRORS=docker.io=artifacts.example.com/dockerhub timmy run --rm alpine
```

Names are normalized as Docker does: `postgres` is `docker.io/library/postgres`, so `postgres:16` comes from `registry.example.org/library/postgres:16`. The longest matching name wins, so `docker.io` covers the rest of Docker Hub, and `alpine` comes from `artifacts.example.com/dockerhub/library/alpine`. Tags and digests stay as they are, and timmy checks a pinned digest. The image keeps its own name locally, so `timmy image list` shows `postgres:16`. Pushes go to the registry that the name says.

A private mirror uses the credentials of `timmy registry login` for its registry. The daemon does not send a mirror the credentials that a Docker client sends for the original registry. Builds and the pods of `timmy cluster` pull through the mirrors of whole registries, such as `docker.io` and `ghcr.io` above, and fall back to the registry itself. Mirrors of single repositories do not apply to them. Pods pull from a mirror without credentials. A running daemon's builder keeps the mirrors that it started with.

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
- Each service runs once: `scale` and `deploy.replicas` are ignored, as are `privileged`, `cap_add`, `devices` and a `network_mode` other than `host`.
- A service's guest has its CPUs and its memory, and nothing to share them out or limit them further: reservations, `pids_limit`, `cpu_shares`, `mem_reservation` and the other settings of resources are ignored.
- A config or secret that is `external` or has a driver is an error, and the `secrets` of a build are ignored.

A service's guest has the CPUs and the memory of its `cpus` and `mem_limit`, or of `deploy.resources.limits`, and otherwise those of a container of `run`. A service that names no `platform` runs the host's, and an image that has none for it the other's, as `run` does; one that is built is built for the host's. The builds of `compose run` and `compose build` have the builder of `timmy build`, whose CPUs and memory `compose build --cpus` and `--memory` set.

`init`, `read_only` and `tmpfs` work as `--init`, `--read-only` and `--tmpfs` of `run` do, and so does a volume of type `tmpfs`. A volume without a source is part of the container's own file system. When the service is `read_only`, it is a copy in memory of the image's files there, which the service can change.

Named volumes are [volumes](#volumes) named after the project and the volume, such as `myapp_data`. On the host their files belong to you. The owner that a container gives a file holds for as long as `timmy` runs: an image that takes ownership of its data directory when it starts, as `postgres` does, keeps its data in a volume, and takes ownership again the next time.

## Kubernetes

`timmy cluster` boots a single Kubernetes node in a Roomette guest and runs until Ctrl-C. Use `kubectl` in another terminal. The control plane and workloads share the node, which defaults to 2 CPUs and 4 GiB. The API listens on an available loopback port.

```sh
timmy cluster --name dev
# In another terminal, once timmy selects the context
kubectl get nodes
kubectl get pods -A
```

Timmy adds the cluster, user and context to your kubeconfig and selects that context. Use `--kubeconfig PATH` to choose the file. Otherwise Timmy uses the first path in `KUBECONFIG`, or `~/.kube/config`, and checks all files in the search path for an existing name.

Ctrl-C, or closing the terminal, stops the guest at once and discards its disk. Timmy rereads the kubeconfig, removes its temporary entries and restores the preceding context if it is still available. A context you selected while the cluster ran stays selected. The next run starts an empty cluster with new certificates: deployments, secrets, persistent volumes and the images that pods pulled do not carry over. If timmy could not clean up, as after `kill -9`, the next run of the name says how to remove the entries that are left.

The first run pulls `docker.io/kindest/node:v1.35.5` by digest. The node image includes the Kubernetes control plane, etcd, kube-proxy, CoreDNS, the pause image, kindnet and the local-path provisioner, the default StorageClass. Later runs boot from timmy's image cache. A [mirror](#registry-mirrors) of `docker.io` serves the node image too, with the same digest.

`--cpus`, `--memory` and `--api-port` set the node size and host port. `--cni PATH` installs a pod network from a manifest, and `--cni NONE` leaves installation to you.

## Docker API

`timmy daemon` serves the Docker Engine API, so that `docker`, `docker compose`, Testcontainers and other clients of Docker run their containers with timmy. It runs in the foreground and listens on `docker.sock` in the storage directory, or on Windows on the named pipe `//./pipe/timmy`. Only you can open either.

```sh
timmy daemon
# In another terminal
docker run --rm -it alpine
docker compose up --build --wait
```

The daemon selects a Docker context for its endpoint in `DOCKER_CONFIG` or `~/.docker`. It uses `timmy` when available and prints the selected name. On exit it restores the previous context if its own is still selected, and removes the temporary context it created. A pre-existing context for the endpoint stays. `--no-context` leaves context management to you. If your shell sets `DOCKER_HOST` or `DOCKER_CONTEXT`, use `docker --context NAME` to select the printed context explicitly.

`--host` listens elsewhere: `unix://PATH`, `npipe:////./pipe/NAME`, or `tcp://127.0.0.1:PORT`, which has neither TLS nor a login, so whoever reaches it runs containers with your files. The daemon speaks version 1.47 of the API, and clients of version 1.24 and later talk to it.

Press Ctrl-C to stop the daemon. Each container that runs gets its stop signal and its stop timeout, by default ten seconds, to exit. Containers, with their files and logs, networks and volumes stay for the next daemon, which starts again the containers whose restart policy is `always`, or `unless-stopped` where they were not stopped.

Each container runs in a guest of its own, as one of `timmy run` does, and the guests run in the daemon's process. A container starts from its image's disk and keeps what it changes in a copy-on-write layer of its own below `containers` in the storage directory, with its log beside it: when it runs again, also with the next daemon, it has the files that it changed. A link to the image's disk beside them keeps that disk until the container is removed. `docker exec` and health checks run processes in the container's guest, beside its own. `--cpus` and `--memory`, and in Compose `cpus`, `mem_limit` and `deploy.resources.limits`, are its guest's CPUs and memory, as with `timmy run`: by default 1 CPU and 2 GiB, where a fraction of a CPU counts as a whole one. Images are timmy's: `docker pull`, `docker images` and `timmy image list` see the same ones, and the volumes are those of `timmy volume`.

A network is one as a project of `timmy compose run` has: the containers on it reach each other by name, by alias and by their short ID, on any port, and the host reaches them through the ports that they publish. `bridge`, the default, is such a network, `host` shares the host's `localhost` as `timmy run` does, and `none` has no network at all.

`docker build` and the builds of `docker compose` run BuildKit in a guest of its own, of the size and with the cache of `timmy build`'s. It starts with the first build and stops two minutes after the last one, and `timmy build` with the same storage directory waits for it to stop. The image goes to timmy's images, and with `--push` the daemon pushes it from there with your credentials of `docker login`, also to a registry on the host's `localhost`.

These work with `docker` 29 and `docker compose` 5:

- `run`, `create`, `start`, `stop`, `restart`, `kill`, `rm`, `wait`, `attach`, `logs`, `exec`, `ps` and its filters, `inspect`, `top`, `port`, `rename`, `cp`, `update` of the restart policy, CPUs and memory, and `container prune`. `run` with `-i`, `-t`, `-d`, `--rm`, `-e`, `-w`, `-u`, `--entrypoint`, `--name`, `--hostname`, `--add-host`, `-p`, `-P`, `-v`, `--mount`, `--tmpfs`, `--read-only`, `--init`, `--cpus`, `--memory`, `--restart`, `--stop-signal`, `--stop-timeout`, `--health-cmd` and the other options of health checks, `--network`, `--network-alias` and `--platform`.
- `pull`, `push`, `login`, `images`, `image inspect`, `history`, `tag`, `rmi`, `image prune`, `save`, `load`, `build` and `buildx build` with `--push`, `--output` and `--platform`.
- `volume` and `network` with `create`, `ls`, `inspect`, `rm` and `prune`, and `network connect` and `disconnect`.
- `version`, `info`, `events`, `system df` and `context`.
- `compose up` with `-d`, `--build` and `--wait`, `depends_on` with `service_healthy`, and `compose down`, `ps`, `logs`, `exec`, `run`, `stop`, `start`, `restart` and `build`.
- Testcontainers for Go, with `TESTCONTAINERS_RYUK_DISABLED=true`, and `devcontainer up` and `exec` of the Dev Containers CLI.

What differs from Docker:

- A container is on one network: of those it has, the one of highest `gw_priority`, then one other than `bridge`, then the first by name. A container that runs is neither connected to a network nor disconnected from one.
- Containers share nothing but networks and volumes: `--network container:NAME` is refused, and `--pid`, `--ipc`, `--device`, `--privileged` and `--cap-add` are ignored. A Unix socket of the host, such as the daemon's own, cannot be mounted into a container, so Testcontainers' Ryuk does not start.
- `pause`, `unpause`, `commit`, `export`, `import`, `diff`, `search`, plugins and swarm mode, with its services, stacks, secrets and configs, are not supported.
- A build's `FROM` images come from their registries: an image that is only among timmy's images, built or loaded, is not a base for another build. The legacy builder, `DOCKER_BUILDKIT=0`, is not supported, and `builder prune` frees nothing.
- `docker cp` with a container that does not run starts a guest of its own for each request, which takes about a quarter of a second, and a start of the container waits for it. That guest has the container's files, but not its volumes.
- `docker stats` reports the CPUs and the memory of the guest, and no usage. The process IDs of `top` are those in the guest.
- On Windows the daemon listens on its named pipe, which no Docker client has been tried with yet.
- Logs have one driver, timmy's: a file of up to 16 MB, or the `max-size` of `--log-opt`, and the one before it. Other drivers and options are ignored. Events are kept in memory, the last thousand.
- Volumes have no drivers or options, and networks no subnets or drivers of their own.

## Development

Timmy mounts its own Alpine guest on the kernel embedded by Roomette. Timmy pulls OCI images, BuildKit builds them, and `crun` starts their processes. Roomette’s kernel picks the guest CPU from each program’s ELF header, so `linux/arm64` and `linux/amd64` images run on its AArch64 and x86-64 CPUs without an emulator in the guest. x86-64 programs run up to the x86-64-v3 level (AVX2), and on a host whose processor has AVX-512 up to x86-64-v4. arm64 programs may use SVE.

Run `task roomette:local` to build `./timmy` with the Roomette module in your Go workspace. For a new workspace, put the checkout in `../roomette`. The local Go workspace also applies to `go build` and `go test`. Use `task roomette:download` to update and build the published module, or `GOWORK=off` for an individual command.

Set `ROOMETTE_KERNEL` to load a specific kernel file, `ROOMETTE_DIR` to load it from a Roomette checkout, or `ROOMETTE_DISTRO` to supply a guest root disk: an image as it is, or one compressed as `internal/guest/build.sh` makes it.

To embed the CLI, import `github.com/adrianliechti/timmy/cli` and call `(cli.Command{Name: "mytool container"}).Run(ctx, args)`.

Run `go test ./...` for unit tests, or set `TIMMY_TEST_GUEST=1` to include guest tests. `task guest:build` rebuilds the embedded guest with Docker from `internal/guest/Dockerfile` and records its checksum, which `go test` checks. The Alpine image, its packages, the Debian tools and the releases of BuildKit and crun are pinned, so a rebuild makes the same image. Alpine keeps only the latest version of a package, so once one is updated the build fails until the Dockerfile names the new versions.

[CI](.github/workflows/ci.yml) runs for pull requests, for pushes to main and by hand, but not for a change of Markdown or the license alone. It checks the formatting and the syntax of the shell scripts, and vets and builds for Linux, macOS and Windows on x86-64 and ARM64. Then it runs `go test -short ./...` and, with `TIMMY_TEST_GUEST=1`, `go test ./...` on five of GitHub's hosted runners: Linux on x86-64 (`ubuntu-24.04`) and ARM64 (`ubuntu-24.04-arm`), Windows on x86-64 (`windows-2025`), and macOS on ARM64 (`macos-15`) and x86-64 (`macos-15-intel`). Roomette needs no hypervisor, so each of them boots the guest. Tests of the host's side cover the daemon's Unix socket, TCP and named pipe, volume sources with Windows paths, sparse disks, a pseudoterminal as a container's terminal, and input that a container's end cancels. The Compatibility job puts the hosts' results side by side with Roomette's [tools/ci](https://github.com/adrianliechti/roomette/tree/main/tools/ci) and compares them with the last run on main: a test that fails where it passed before is annotated on the run.
