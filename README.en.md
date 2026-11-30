# Morde

[简体中文](README.md) | [English](README.en.md) | [日本語](README.ja.md)

![Morde multi-device AI workspace concept](images/readme/morde-cover.png)

<div align="center">

**Give Morde the complex work. Save your attention for the decisions that matter.**

Backend · iOS · PC · Administration Web

</div>

## What Morde is

**Morde is an AI colleague that sees complex product and engineering work through to delivery.** Product managers, designers, and engineers describe the outcome they want and the boundaries Morde must respect. It learns the project, questions faulty assumptions, and works within its permissions to deliver results you can verify. Work continues when you go offline. When a decision is yours to make, Morde brings you the question and a recommendation.

### What working with Morde should feel like

1. **It understands the brief and speaks up.** Morde uses project context, past decisions, and your preferences. For low-risk, reversible details, it states its assumption and proceeds. If requirements conflict, a premise is wrong, or an ambiguity could change the outcome, it explains why and asks only the question that matters.
2. **You can step away and still know where things stand.** Morde breaks down the work, picks it up after an interruption, and handles related problems within scope. You can see what is done and what remains. It reports meaningful progress and flags major risks immediately. A decision brief tells you what happened, who is affected, the options, its recommendation, and what happens if you take no action.
3. **An idea can become a change the team can review.** Product managers and designers can start with a requirement, a prototype, or acceptance criteria. The resulting code change has a clear scope, follows project conventions, and comes with tests the team can repeat. Engineers retain the decisions on key architecture, merges, and releases.
4. **You repeat less as you work together.** Confirmed conventions, common commands, and acceptance procedures become workflows you can inspect and edit. Morde reuses them when they fit, flags stale or conflicting rules, and keeps one-off instructions scoped to the task.

### How Morde earns trust

- **Skills capture how the team works.** A bug-fixing skill can record how to reproduce a defect, make the smallest fix, and run the regression checks.
- **Architecture enforces the boundaries.** Workspaces have clear limits, tools return receipts for well-defined inputs, tests are repeatable, and interrupted work can resume. High-risk actions wait for approval before execution.
- **The harness supplies the proof.** Test evidence identifies the final candidate. The result comes back to the original conversation and distinguishes what changed, what was verified, and what remains unverified. If blocked, Morde delivers the usable work and explains the cause and next step.

**If you hand Morde a task at night, can you open the same conversation the next morning and tell what it delivered, why you can trust it, and what you still need to decide, without reading the logs?**

The first two scenarios are turning an ambiguous request into a change with testable acceptance criteria and taking a real defect from reproduction through verification. More scenarios follow those two.

> **Project status: in development.** The cloud computer, workbench, and core services have local Linux validation records. Multi-device conversations, DSH sub-agents, task recovery, and manual folder synchronization have implementations and local tests. First-milestone acceptance is still incomplete for real models, the designated cloud computer, PC/iOS continuity, and actual file transfers. Project upload is disabled by default. See the [first-milestone requirements](AGENTS.md) and [acceptance record](docs/实施/Morde第一里程碑收口三会话并行实施/A-云端Agent与公共合同实施任务todo清单文档.md).

## Four product endpoints

| Component | Role and implementation |
| --- | --- |
| **PC** | The `morde-pc` desktop client hosts the user-facing workspace for conversations, tasks, cloud computers, and local folder synchronization. |
| **iOS** | A native client built on shared nanoMuse source for conversations, progress, results, and authorized capabilities. |
| **Administration Web** | Manages users and registration reviews, cloud computers, workspaces, models, configuration, usage, and audit records through the shared backend and permission system. |
| **Backend** | Go services handle accounts, APIs, tasks, data, authorization, gateways, and background work; PostgreSQL stores business data, DSH provides the cloud Agent Runtime, and Host Runtime and workspace synchronization support cloud computers and workspaces. |

Cloud runtimes, cloud-computer workbenches, and shared UI code are implementation components of these four endpoints, not additional endpoints. User-facing interfaces are provided by `morde-pc` and the native iOS client; Administration Web is for administrators and does not provide a regular-user or mobile Web client.

## Capabilities

### Conversations, tasks, and ongoing collaboration

- **Conversation as the entry point:** Clients include interfaces for conversations, messages, task progress, and approvals. The backend persists messages and task state and supports reconnection recovery, message deduplication, and isolation between conversations.
- **Long conversations:** DSH context compaction and authorized retrieval and pagination of original conversation history are implemented; original messages remain available to view. Cross-device scenarios exceeding a real model's context window are still awaiting acceptance.
- **Main agent and sub-agents:** A main agent can coordinate sub-sessions for complex work. Parallel execution, result handoff, checkpoints, and recovery have local test coverage; complete collaboration driven by a real model is still awaiting acceptance.
- **Interaction during execution:** Message routing distinguishes follow-up questions, changes, status requests, stop requests, and independent tasks. Ambiguous associations require clarification. The related concurrency and cancellation boundaries have local tests.

### Cloud computers and tools

- **Cloud computers and workspaces:** Host creation, management, and gateway access are implemented, along with a workbench providing remote desktop, terminal, files, and VS Code entry points. Workspace data is independent of the Host lifecycle.
- **Tools and models:** Cloud agents access models through the Morde model gateway and capabilities through the tool broker and MCP. Search sources, project file access, and authorization boundaries for designated-computer operations have been tested with local substitutes; real-world capabilities depend on deployment configuration and acceptance.
- **Personal workspace:** The repository includes pages or backend capabilities for profiles, memory, feed, ideas, a library, goals, schedules, and notifications. Morde will continue integrating Muse-inspired personalization, automation, skills, connectors, and artifacts; coverage depends on implementation and acceptance.
- **Authorization and administration:** Access to users, conversations, tasks, and computers follows the existing permission boundaries. The relevant services and clients handle operation approvals, audit records, and credentials.

## Experience preview

The first row shows the current PC user interface and Administration Web in local demo mode with simulated data. The second row shows AI assistant and iOS design concepts. The screenshots are in Chinese; they do not demonstrate completed real tasks or acceptance.

<table>
  <tr>
    <td align="center"><img src="images/readme/pc-mock.png" alt="PC user interface in local demo mode" /><br /><strong>PC interface · local demo</strong></td>
    <td align="center"><img src="images/readme/admin-mock.png" alt="Administration console in local demo mode" /><br /><strong>Administration console · local demo</strong></td>
  </tr>
  <tr>
    <td align="center"><img src="images/readme/ai-assistant.png" alt="AI assistant conversation design concept" /><br /><strong>AI assistant · design concept</strong></td>
    <td align="center"><img src="images/readme/ios-design.png" width="240" alt="Target design concept for the iOS client" /><br /><strong>iOS client · target design concept</strong></td>
  </tr>
</table>

More design references: [PC workbench](images/readme/pc-workspace.png) · [Cloud computer](images/readme/cloud-computer.png) · [iOS interaction design](docs/设计图/Morde-nanoMuse融合后iOS手机端目标态设计稿.html).

## Architecture

```mermaid
flowchart TB
    User[User] --> PC[PC (Electron and user interface)]
    User --> IOS[iOS]
    Admin[Administrator] --> Console[Administration Web]
    PC --> Server[Morde backend]
    IOS --> Server
    Console --> Server
    Server --> DB[(PostgreSQL)]
    Server --> DSH[DSH cloud Agent Runtime]
    DSH --> Model[Morde model gateway]
    DSH --> Tools[Tool broker / MCP]
    Tools --> Server
    Server --> Host[Host Runtime / cloud computer]
    Host --> Workspace[Workspace]
```

Cloud agents use **DeepSeek Harness (DSH)** as their single Agent Runtime, connecting models, tools, sessions, and checkpoints through existing project plugins and adapters. Main agents and sub-agents do not introduce a second Agent Runtime. Task authorization, approvals, credentials, and operation records remain subject to Morde's business boundaries.

**Technology:** Electron, React, TypeScript · Swift / iOS · Go, PostgreSQL · DSH, MCP · Docker, OpenSandbox, runsc.

## First milestone

The current priority is the **foundational PC, iOS, and backend-agent workflow**:

1. **Continuity across devices:** Converse on PC and iOS and see real replies, task progress, and results. After closing a client or a brief disconnection, users can resume viewing accepted tasks; retries must not repeat execution.
2. **Long and multiple conversations:** Preserve original chat history and use authorized history. Keep messages, tasks, and results isolated across conversations and accounts.
3. **Computers and tools:** Perform an observable interface operation and a terminal command on the designated authorized cloud computer. Search results provide verifiable sources, and unavailable resources are reported accurately.
4. **Agent collaboration:** The main agent coordinates multiple sub-agents as needed, checks and summarizes their actual results, and accepts follow-up questions, changes, or requests to stop a specified task during execution.
5. **PC folder synchronization:** After the user confirms the local folder, target computer, project name, and scope, manually synchronize to `~/workspace/project/<project-name>/` while preserving relative directories. The project name defaults to the local folder name. Each synchronization is user-initiated; local additions, changes, and deletions are applied only after another click. Deletions affect only the corresponding previously synchronized content, and cloud changes are not synchronized back to the PC. Conflicts or an inaccessible root preserve affected content and prompt the user.

These are **goals and acceptance requirements**, not a list of completed features. The synchronization flow has local tests for its entry point, conflicts, and recovery, but actual file transfers, devices, and failure scenarios are still awaiting acceptance. Until acceptance passes, `project_upload_enabled` remains disabled. See [AGENTS.md](AGENTS.md) for the full requirements, the [first-milestone design](docs/Morde第一里程碑收口技术设计方案.md), and its [acceptance record](docs/实施/Morde第一里程碑收口三会话并行实施/A-云端Agent与公共合同实施任务todo清单文档.md).

## Repository structure

| Path | Contents |
| --- | --- |
| [`clients/desktop/`](clients/desktop/) · [`web/portal/`](web/portal/) | PC client, local bridges, PC user interface, and Administration Web pages |
| [`clients/nanoMuse/`](clients/nanoMuse/) | Native iOS project, shared nanoMuse source, and third-party notices |
| [`web/workbench/`](web/workbench/) | Cloud-computer workbench shared by PC and iOS |
| [`server/`](server/) · [`runtime/morde-cloud-runtime/`](runtime/morde-cloud-runtime/) | Go services, APIs, Gateway, MCP, background tasks, database migrations, and DSH cloud Agent Runtime |
| [`runtime/morde-runtime/`](runtime/morde-runtime/) · [`runtime/morde-sync/`](runtime/morde-sync/) | Host Runtime and Workspace synchronization engine |
| [`images/`](images/) · [`deploy/`](deploy/) | Runtime images and deployment configuration |
| [`docs/`](docs/) · [`examples/`](examples/) | Design, implementation, and acceptance documentation, plus integration examples |

## Development and deployment

### Preview the PC user interface and Administration Web locally

With Node.js 24, run the following from the repository root:

```sh
npm --prefix web/portal ci
VITE_MOCK_API=1 npm --prefix web/portal run dev
```

Open `http://127.0.0.1:5173/` to preview the PC user interface or `http://127.0.0.1:5173/admin/login` to preview Administration Web. Browser preview is a development method for the PC interface, not a separate web user client. The local demo username and password are both `demo`. Demo mode uses simulated data and does not connect to a real AI service or cloud computer.

### Continue development

- **iOS:** macOS and Xcode are required. See the [iOS development guide](clients/nanoMuse/docs/ios.md) for the project, build, and signing instructions.
- **Backend and deployment:** See the [single-machine deployment guide](deploy/single/README.md) for the target environment and its Docker, runsc, networking, storage, and security prerequisites. The [cloud DSH runtime guide](deploy/cloud-dsh/README.md) covers the runtime environment. Cloud DSH and project upload are disabled by default in the current deployment configuration; complete their respective environment and security acceptance before enabling them.
- **Interfaces and collaboration:** The [OpenAPI contract](server/openapi/portal.yaml) defines the HTTP interfaces. See [server/AGENTS.md](server/AGENTS.md) for backend conventions and the [Agent example](examples/agent/README.md) for MCP integration.

Most linked project documentation is currently in Chinese.
