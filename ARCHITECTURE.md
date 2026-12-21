# Architecture

How ESP RainMaker Neo's backend is put together. For what the product does, see the [README](README.md); for where each directory is, see [Repository layout](BUILD.md#repository-layout); for each feature, see its spec in [docs/en/specs/](docs/en/specs/).

## Product layer

What people and devices use to reach the cloud. [README](README.md#repositories) lists the repository of each.

```mermaid
flowchart LR
    FW["Firmware SDK<br/>runs on devices"]
    HOME["ESP RainMaker Home<br/>phone app for end users"]
    SDK["App SDK, Matter App SDK<br/>TypeScript"]
    ADM["Admin dashboard<br/>for admins"]
    CLI["esp-morpheus CLI<br/>for users, admins and tests"]
    VA["Voice assistants<br/>Alexa, Google Home, SmartThings"]
    MCPC["MCP clients<br/>AI assistants"]
    CLOUD["Cloud backend<br/>this repository"]
    HOME -->|built on| SDK
    FW --> CLOUD
    SDK --> CLOUD
    ADM --> CLOUD
    CLI --> CLOUD
    VA --> CLOUD
    MCPC --> CLOUD
```

## Code layer

Every Go package under `src/` sits in one layer and imports only the layers below it ([go-rules.md](.claude/rules/go-rules.md#layers) holds the rule and its exceptions).

```mermaid
block-beta
  columns 1
  H["Handlers · src/MODULE/handlers/** · one Lambda each"]
  S["Service packages · src/MODULE/NAME · business logic, cross-table work"]
  D["DB packages · src/MODULE/db/TABLE_db · one DynamoDB table each, with its RBAC check"]
  A["AWS wrappers · src/awsutils/SERVICEutil · one AWS service each"]
  U["Utilities · src/utils · shared helpers"]
  style H fill:#e7f5ff,stroke:#1971c2
  style S fill:#d3f9d8,stroke:#2b8a3e
  style D fill:#fff3bf,stroke:#e67700
  style A fill:#ffe8cc,stroke:#d9480f
  style U fill:#f1f3f5,stroke:#868e96
```

The modules under `src/` and which builds on which. `rmneo` is the core: every module builds on it, so the arrows show only what else a module builds on.

```mermaid
flowchart TB
    subgraph modules["Modules"]
        direction LR
        gva --> alexa
        smartthings --> alexa
        alexa --> espuser
        gva --> espuser
        smartthings --> espuser
        mcp ---> espuser
        sidewalk ---> claim
        bridge
        controller
    end
    modules ==>|every module builds on| rmneo["rmneo (core)"]
    style rmneo fill:#d3f9d8,stroke:#2b8a3e
    style modules fill:#f8f9fa,stroke:#adb5bd
```

The core also imports six of these modules back: `alexa`, `bridge`, `espuser`, `gva`, `sidewalk`, `smartthings`.

## Infra layer

The AWS services a request passes through. Each box is a kind of resource, not one resource. Each picture is drawn by `make diagrams` from its Mermaid source file.

**Device path.** A device talks MQTT; a Lambda answers it by publishing to its topic or updating its shadow.

![Device path](docs/diagrams/infra-device-path.svg)

Source: [docs/diagrams/infra-device-path.mmd](docs/diagrams/infra-device-path.mmd)

**App path.** Apps, the dashboard, voice assistants and MCP clients call over HTTPS.

![App path](docs/diagrams/infra-app-path.svg)

Source: [docs/diagrams/infra-app-path.mmd](docs/diagrams/infra-app-path.mmd)

**Sign-in.** End users sign in at ESP User; admins sign in at Cognito.

![Sign-in](docs/diagrams/infra-sign-in.svg)

Source: [docs/diagrams/infra-sign-in.mmd](docs/diagrams/infra-sign-in.mmd)

## Service layer

What a User and an Admin work with. Every box is a noun from [docs/GLOSSARY.md](docs/GLOSSARY.md); every line says how two of them relate, and its ends say how many (one, or zero or more).

![Service layer](docs/diagrams/service-layer.svg)

Blue: what a User works with. Green: what a Node holds. Amber: how a Node connects. Purple: what an Admin works with.

Source: [docs/diagrams/service-layer.mmd](docs/diagrams/service-layer.mmd)
