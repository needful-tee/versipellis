![Versipellis - The Data Flow Shape Shifter](./images/banner.jpg)

# Versipellis - The Data Flow Shape Shifter

<!-- Waiting for Google Gemini to index this repo, so the link won't lead to a 404.
[![Code Wiki](https://img.shields.io/badge/Gemini-code_wiki-007d9c?logo=googlegemini)](https://codewiki.google/github.com/needful-tee/versipellis)
-->
[![Ask DeepWiki](https://img.shields.io/badge/DeepWiki-007ec6?labelColor=gray&logoColor=white&logo=data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAACAAAAAgCAYAAABzenr0AAAACXBIWXMAAAPoAAAD6AG1e1JrAAACIUlEQVRYw%2B2XP2gUQRTGv7d3JhYWQawkIBaCVWzETos0gmAnVoKNTSoLK0E7EQQrC20sBVFBtLPQRgTBtBaKjYgIQUSxiJq7fT%2BLvCGPJZdNLt4dQj5Y3u7sznzfzLw/s9IO/icANiniCujEfWdsQgBLxAbsbraPZcmBfcAt4DNwKQsZNfEUsAB8YRV12LfA6ZHuedg7AO7ed/c%2BUBcbQhbiu%2B6wXIM6EnZWkszMJe2Ke0n6I2la0v51hFeSMLN6OwIK6jJwEBdUYb2MAxRSz6sY4geiahFgLe1Hwq6YWe3us8AN4FQQU4QM64SPY69Xyr43fADgNjAPXHb3peSsD4FDQ0VLEjAHvIhBPS6AHvA1bBO9JPAXcHFbIRtJ5yzwIQZ9CZwAusDJENIkLqsG8DpNyIZJwSUk9wLHgakcesC1JCCjiHm1kYDNOEjptCxpSVK/8f73OFLxPLAYM3oCzEX7MXf/lJbc/8kWpA4HgQdpYI9IWAbeh83whi84cHXL%2B58EPBoQhnmm94EzwE3gZ2p/Dhzdbhg%2BTaRr01x7ftb4/jBwFzjXrCvDpmLW9crVLNeR9CaapoGemb2TdCERW1tNaBNQ8jktwmozqwtpqRNtdWAjARYk39IS12ZWRX7vmJmA71nQZgi36gN7gCvAj5xc3P0jcH7kx7Ik5IC73wsh14GZsZySow5002l4Jr0b6%2Bm4eSyvpAn8lEzsx2QHo8RfUrlN%2BuPq4ksAAAAASUVORK5CYII=)](https://deepwiki.com/needful-tee/versipellis)
[![Go Reference](https://pkg.go.dev/badge/needful-t.ee/versipellis.svg)](https://pkg.go.dev/needful-t.ee/versipellis)
[![Codecov](https://codecov.io/gh/needful-tee/versipellis/graph/badge.svg?token=9kJ6rPfqMS)](https://codecov.io/gh/needful-tee/versipellis)
[![OpenSSF Best Practices](https://www.bestpractices.dev/projects/14316/badge)](https://www.bestpractices.dev/projects/14316)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/needful-tee/versipellis/badge)](https://scorecard.dev/viewer/?uri=github.com/needful-tee/versipellis)
[![SLSA 3](https://slsa.dev/images/gh-badge-level3.svg)](https://github.com/needful-tee/versipellis/attestations)

Versipellis (`versi`) is a versatile, scalable tool for transferring and transforming data reliably across services, networks, protocols and formats, without altering the data itself.

It is an easy-to-use adapter and conduit around data pipelines, sources, and sinks. It can move and restructure data of any shape or size, with adjustable security in transit and at rest - while maintaining strong safeguards against corruption and loss, or latency and crashes under heavy load.

In other words: ["We should take all this data and push it somewhere else!"](https://knowyourmeme.com/memes/push-it-somewhere-else-patrick)

[![Let's take all this data, and push it somewhere else](./images/patrick_meme.png)](https://knowyourmeme.com/memes/push-it-somewhere-else-patrick)

The primary design principles of this project are: ease of use, efficiency at scale, security, low footprint, and maintainability.

## Getting Started

1. Choose any of the installation options below
2. [Quickstart demos & tutorials](./docs/tutorials/README.md)
3. [Configuration reference](./docs/config/README.md)

### Installation Option 1: Docker Image

<https://github.com/needful-tee/versipellis/pkgs/container/versipellis>

Command line example:

```shell
docker run -d --name my-versi-container \
       -v $HOME/versi/config:/app/config -v $HOME/versi/data:/app/data \
       -p 2678:2678/tcp -p 3678:3678/udp -p 127.0.0.1:4678:4678/tcp \
       ghcr.io/needful-tee/versipellis:latest
```

- Platforms: Linux (amd64/arm64)
- Volumes / mount points:
  - `/app/config` - app and database configuration files, TLS certificates
  - `/app/data` - [dead-letter queue](./docs/dead_letter_queue.md) (data that was received but not delivered)
- Ports (optional, configurable, and used by convention in the documentation and examples):
  - `2678/tcp` - HTTP/1.1 and HTTP/2 receivers
  - `3678/udp` - HTTP/3 receivers
  - `4678/tcp` - OAuth 2 callback webhooks
- Already bundled and tested with:
  - Oracle Instant Client
  - unixODBC

### Installation Option 2: Precompiled Executable Binary

<https://github.com/needful-tee/versipellis/releases/latest>

- Platforms:
  - Linux (amd64/arm64)
  - macOS (amd64/arm64)
  - Windows (amd64 only)
- Optional runtime dependencies:
  - [Oracle Instant Client (basic lite)](https://www.oracle.com/database/technologies/instant-client.html) - needed only for Oracle Database
  - [unixODBC](https://github.com/alexbrainman/odbc/wiki) - needed only for ODBC, and only on Linux and macOS

Each release has a [GitHub artifact attestation](https://github.com/needful-tee/versipellis/attestations) (SLSA build provenance), which is also attached to it as a `.intoto.jsonl` file (a Sigstore bundle). To verify a downloaded archive, use the [GitHub CLI](https://cli.github.com/):

```shell
gh attestation verify versipellis_<version>_<os>_<arch>.tar.gz --repo needful-tee/versipellis \
   --signer-workflow needful-tee/versipellis/.github/workflows/release.yml
```

Add `--bundle versipellis_v<version>.intoto.jsonl` to check the archive against the downloaded file instead of fetching the attestation from GitHub.

### Installation Option 3: Build From Source

Required Go version: [1.27](https://go.dev/dl/)

Command line:

```shell
CGO_ENABLED=0 go build ./cmd/versi && ./versi -h
```

Or:

```shell
CGO_ENABLED=1 go build -tags=odbc ./cmd/versi && ./versi -h
```

- `CGO_ENABLED=1` - optional, needed only for Oracle Database and unixODBC
- `-tags=odbc` - optional, needed only for unixODBC

## Supported Inputs

### HTTP Input

- Protocols: HTTP/1.1 and HTTP/2 (TCP), HTTP/3 (QUIC/UDP)
- Directions: pull (retrieve from servers), push (receive from clients)
- Encryption: none, TLS, mTLS
- Content encoding: `identity` (none), `gzip`
- Authentication and authorization (pull only):  
  username + password (RFC 7617), static keys/tokens, OAuth 2, JWT

### SQL Input

Supported SQL-based databases:

- Amazon Redshift
- CockroachDB
- MariaDB
- Microsoft SQL Server
- MySQL
- ODBC
- Oracle Database
- PostgreSQL
- SAP HANA
- Snowflake
- SQLite

## Supported Outputs

### Zero Config

- Stdout
- Local filesystem ([dead-letter queue](./docs/dead_letter_queue.md))

### HTTP Output

- Directions: push (send to servers)
- Same feature set as [HTTP input](#http-input) above
  - Including authentication and authorization
  - Not including content encoding, i.e. compression (yet)
