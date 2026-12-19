# Configuration examples

Replace `owner/repo` with the assigned project ID (`READYCI_PROJECT_ID`).

## Go module without external dependencies

```yaml
project_id: owner/repo
checks:
  test:
    command: go test ./...
```

## Node 24 with package-lock.json and offline tests

The reserved `dependencies` check warms the npm cache. Tests start in a fresh
workspace, so reinstall from that cache in `prepare`. The test has no network access.

```yaml
project_id: owner/repo
network:
  mode: none
  warm_mode: allowlist
  warm_allowlist: [registry.npmjs.org]
cache:
  key_files: [package-lock.json]
checks:
  dependencies:
    runtime_requirements:
      node: "24"
    command: npm ci
  test:
    runtime_requirements:
      node: "24"
    prepare: npm ci --offline
    command: npm test
```

## Before the first run

- Each job prepares its own runtimes. Warming a package cache does not install
  the SDK for tests. Check download warnings separately for each network policy.
  Leave download hosts out for installed tools and worker SDK disks.
- For pnpm, declare Node and pnpm, preserve integrity pins and invoke pnpm directly.
  A test that downloads pnpm needs `registry.npmjs.org` even with an offline install.
- When upstream offers equivalent Ruby jobs, the hosted CI image includes Ruby
  3.4. Use the same version for Bundler and tests. Report any matrix substitution.
  Bundler's public RubyGems source uses both `rubygems.org` and `index.rubygems.org`.
- Ruby is read-only. If CI requests a RubyGems update, install `rubygems-update`
  in the job's `GEM_HOME` with the upstream version constraint. Prepend its
  `lib` directory to `RUBYLIB` and verify `gem --version`. Before `bundle install`,
  install the matching Bundler so its gem metadata agrees with the loaded code.
  Use `gem install bundler --version "$(ruby -rbundler/version -e 'puts Bundler::VERSION')" --no-document`.
  `gem update --system` targets the shared installation.
- For pip-installed test tools, use `python3 -m venv /tmp/readyci-tools`
  and `. /tmp/readyci-tools/bin/activate` in `prepare`. The base image
  can lack the `python` alias before activation.

## Missing tools

`prepare` and the command share a shell. Run scripts that call `exit` in a child shell.
Hosted jobs run without sudo. Extract verified packages with their dependencies
under a writable prefix. Check shared libraries, shell modules and data files
before starting a long suite. Tools with fixed system paths may need a build
with a local `--prefix` or a digest-pinned image.

## Maven

Check JDK profiles for disabled plugins or tests. If Apache RAT runs, copy
the repository's license header into the new YAML file. Check parent, root
and module POMs for plugin repositories and Javadoc links. Apache Commons
projects can inherit a link to `jakarta.ee`. Check whether the selected
job fetches it. Check test fixtures for DNS and HTTP requests. On failure,
match `UnknownHost` to the failing goal before allowing a host. Optional
plugins may log DNS errors and continue with cached data.

Prefer the wrapper. Without one, install a compatible Maven in `prepare`.
This example assumes Java 21 with JMODs. Adapt both to the chosen job.

```yaml
project_id: owner/repo
network:
  mode: allowlist
  allowlist: [repo.maven.apache.org]
checks:
  test:
    runtime_requirements:
      java: "21"
    prepare: |
      set -eu
      test -f "$JAVA_HOME/jmods/java.base.jmod"
      tools=$(mktemp -d)
      curl -fsSL https://repo.maven.apache.org/maven2/org/apache/maven/apache-maven/3.9.11/apache-maven-3.9.11-bin.tar.gz -o "$tools/maven.tgz"
      echo "bcfe4fe305c962ace56ac7b5fc7a08b87d5abd8b7e89027ab251069faebee516b0ded8961445d6d91ec1985dfe30f8153268843c89aa392733d1a3ec956c9978  $tools/maven.tgz" | sha512sum -c
      tar xzf "$tools/maven.tgz" -C "$tools"
      export PATH="$tools/apache-maven-3.9.11/bin:$PATH"
    command: mvn --batch-mode verify
```

## Git versions for Python builds

Workers have a synthetic Git baseline. When the build needs the nearest
version tag, enable `sync.git_describe` only for that check. Use a complete
checkout with tags. If the checkout is shallow, obtain the history before
submitting. If authorized, run `git fetch --unshallow --tags` in the source
checkout and confirm HEAD is unchanged. Otherwise report the blocker.
Never hard-code a version or substitute a different commit. Checks that
compare branches need real history on the worker. A version string cannot
supply a merge base. Keep those checks enabled and report missing inputs.

This standalone build example assumes Hatch VCS with the default tag
pattern and Python 3.12. When building before tests, put the version
calculation and build in `prepare` and keep the upstream test command.

```yaml
project_id: owner/repo
network:
  mode: allowlist
  allowlist: [pypi.org, files.pythonhosted.org]
checks:
  test:
    sync:
      git_describe: true
    runtime_requirements:
      python: "3.12"
    prepare: |
      set -eu
      python3 -m venv /tmp/readyci-tools
      . /tmp/readyci-tools/bin/activate
      python -m pip install uv setuptools-scm==10.3.4
    command: |
      set -eu
      test -s .git/readyci/git-describe
      version=$(python -I - <<'PYTHON'
      import tomllib
      from setuptools_scm import get_version
      with open("pyproject.toml", "rb") as f:
          options = tomllib.load(f)["tool"]["hatch"]["version"].get("raw-options", {})
      print(get_version(scm={"git": {"describe_command": "cat .git/readyci/git-describe"}}, **options))
      PYTHON
      )
      SETUPTOOLS_SCM_PRETEND_VERSION="$version" uv build
```

For setuptools-scm projects with standard tag matching, read the project's
`[tool.setuptools_scm]` version and local schemes instead of Hatch's raw options.
Custom tag matching, branch rules and history-dependent scripts need separate review.

`sync.git_describe` only writes a file. Tests can pass with a version derived
from the synthetic commit. With tox, pass the computed version into the
environment that actually builds the package. For example, for an INI
test environment that installs one Hatch VCS project with pip:

```sh
set -eu
test -n "$version"
export SETUPTOOLS_SCM_PRETEND_VERSION="$version"
tox -x 'testenv.pass_env+=SETUPTOOLS_SCM_PRETEND_VERSION' -e "$envname"
installed=$(".tox/$envname/bin/python" -I -c 'from importlib.metadata import version; import sys; print(version(sys.argv[1]))' "$dist")
test "$installed" = "$version"
```

Set `envname` and `dist` for the upstream job and preserve its arguments.
If tox builds a wheel in `.pkg`, also pass the variable with
`-x 'testenv:.pkg.pass_env+=SETUPTOOLS_SCM_PRETEND_VERSION'`. Prefer the
distribution-specific `SETUPTOOLS_SCM_PRETEND_VERSION_FOR_NAME` where the
backend supports it. A global override can affect other source builds.
Compare the result with a full checkout.

## Git comparisons

For a public, clean commit with authorized network access, use a separate
clone for history only. Pin the source and base SHAs from trusted input.
Verify both refs and the uploaded tracked files before tests. Keep the
uploaded workspace as the working tree. For example, in `prepare`:

```sh
set -eu
history=$(mktemp -d)
git clone --quiet --no-checkout -- "$PUBLIC_URL" "$history"
git -C "$history" checkout -q --detach "$SOURCE_SHA"
test "$(git -C "$history" rev-parse HEAD)" = "$SOURCE_SHA"
test "$(git -C "$history" rev-parse origin/main)" = "$BASE_SHA"
git --git-dir="$history/.git" --work-tree="$PWD" diff --quiet --no-ext-diff --no-textconv HEAD --
git -C "$history" merge-base origin/main HEAD
```

For the comparison only, export `GIT_DIR="$history/.git" GIT_WORK_TREE="$PWD"`
and pass both through the test runner. For a tox TOML coverage environment,
use `tox -x 'env.coverage.pass_env+=GIT_DIR,GIT_WORK_TREE' -e coverage`.
Adapt the branch and runner to upstream. Stop on mismatches. Never point
the comparison at HEAD to make it pass.

## Tests that expect a connection timeout

With `network.mode: none`, an unroutable address can fail immediately.
For a test fixture that deliberately connects to an unused private address,
use `image: ubuntu-24.04-ci-docker` and `docker: true`. Create an isolated bridge in
`prepare` with `docker network create --internal --subnet CIDR --gateway GATEWAY NAME`.
Choose a small subnet around the fixture, leave its address unused and put
the gateway elsewhere in the subnet. Keep test egress disabled. This models
an unanswered connection and cannot provide access to a real private service.

## Rust channels and components

Use the installed compiler for a compatible stable job. Honor numeric pins.
The image's rustup home is read-only and archive toolchains don't support
`rustup component add`. For nightly or extra components, install the requested
toolchain in a private directory. Use `rust: installed` for the bootstrap
tools so archive binaries don't shadow rustup. Adapt the channel and omit
unneeded components.

```yaml
project_id: owner/repo
network:
  mode: allowlist
  allowlist: [index.crates.io, static.crates.io, static.rust-lang.org]
checks:
  test:
    runtime_requirements:
      rust: installed
    prepare: |
      set -eu
      RUSTUP_HOME=$(mktemp -d)
      export RUSTUP_HOME RUSTUP_TOOLCHAIN=stable
      rustup toolchain install "$RUSTUP_TOOLCHAIN" --profile minimal --component rust-src
      test -d "$(rustc --print sysroot)/lib/rustlib/src/rust/library"
    command: cargo test
```
