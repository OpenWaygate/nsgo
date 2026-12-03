---
title: 开发环境
description: 从源码构建 NSGo，运行 gallery 并测试改动。
group: 参与项目
order: 80
---

## 环境要求

装有 Xcode 的 macOS 和 Go 1.27.3 或更新版本即可构建 arm64 的所有目标，包括 Android 的 APK。在设备上运行所需的条件见[环境准备](getting-started.md#环境要求)；x86_64 Android 模拟器目标 `android_x64` 还需要 Android NDK，因为 Go 只能通过 cgo 链接 android/amd64。Windows 安装与卸载程序只需 Go 即可构建。

```sh
git clone https://github.com/nsgo-dev/nsgo.git
cd nsgo
```

修改代码前请先阅读 [ARCHITECTURE.md](https://github.com/nsgo-dev/nsgo/blob/main/ARCHITECTURE.md) 和 [AGENTS.md](https://github.com/nsgo-dev/nsgo/blob/main/AGENTS.md)。

## Gallery

gallery 为每个元素、`base` 和 `ui` 组件及服务各提供一个演示。宽窗口在侧边栏按选项卡列出演示，窄窗口在底部栏显示选项卡和设置，演示页面推入其上。在仓库根目录运行：

```sh
go tool nsgo dev examples/gallery                   # nsgo.yaml 的 dev 目标，应用退出后随之退出
go tool nsgo dev examples/gallery-tsx               # 用 TSX 编写的 gallery 组件和应用
go tool nsgo dev -target web examples/gallery       # 在浏览器中运行，直到中断
go tool nsgo dev -target ios_simulator examples/gallery
go tool nsgo dev -target ios examples/gallery       # 在已连接的 iPhone 上运行，由 Xcode 签名
go tool nsgo dev -target android examples/gallery   # 在已连接的设备或模拟器上运行，通过 adb
go tool nsgo build -target all examples/gallery     # 在 examples/gallery/dist 中生成所有平台的包，交付物在 dist/releases
```

## 检查与测试

```sh
go tool nsgo check                 # 检查所有包
go tool nsgo check -target all     # 改为检查所有可用的 Go/Xcode 目标
go tool nsgo test                  # 运行所有包的测试
go tool nsgo test -bench . ./core  # core 的基准测试
(cd benchmark && go run ./runner)  # 与其他框架对比测量
```

`-target` 只检查它指定的目标，不再检查宿主系统，在 NSGo 自己的仓库里也不检查 dev client，这些由不带参数的 `check` 检查。要检查一项改动涉及的平台，把它们都写进同一个检查，例如 `check -target web,android -jobs 2`，不要同时启动多个：`-jobs n` 最多同时检查 n 个目标，每次 `go vet` 使用 n 个编译进程，默认一次检查一个目标并使用 Go 的默认值；同一模块里已有检查在运行时，后启动的检查会提示并等待它结束。CI 的 `check.yml` 会检查所有目标。

检查结果使用展开后的目标名称，例如 `linux` 会展开为 `linux_arm64` 和 `linux_x64`。如果某个目标的构建约束使 `./...` 匹配不到任何包，`check` 会列出被跳过的目标及原因，并继续检查其余目标。如果所有目标都被跳过，命令会失败并说明没有检查任何包。

在仓库根目录或 `internal/dev` 中运行无头测试命令时，它会带上 `nsgodev` 构建标签再测试一次 `internal/dev`（dev client 的文件需要这个标签），让本地和 CI 都运行 dev client 的测试。两次运行使用相同的筛选条件和参数，结果合并到同一份统计和 JUnit 报告中，第二次运行的包名为 `internal/dev [nsgodev]`。

`check -target all` 在任何宿主系统上都会检查 macOS、Windows、Linux、Android arm64 和 Web 目标。有对应 Xcode SDK 时，还会检查 iOS、tvOS 和 watchOS，并集中列出跳过的目标。显式指定的目标（例如 `check -target ios`）在所需工具不可用时仍会失败，与 `all` 一起指定时也一样。一个目标失败不会阻止后续目标的检查，任何必需检查失败都会让命令失败。`build -target all` 仍需要装有 Xcode 的 macOS。在 NSGo 自己的仓库里，每个指定的目标还会带 `nsgotest` 检查平台的测试宿主，且宿主检查与每个被检查的目标都会运行 `go fix -diff` 以防代码回退到旧写法，失败时给出应用修改的 `go fix` 命令。`go fix` 的修复随 Go 版本增加，请和 CI 一样用 `go.mod` 指定的 Go 版本检查；`go fix` 可能在 `slices.Backward` 循环开头留下空行，需手动删除；`harmonyos` 预览目标不在 `all` 里，CI 会单独指定它。

Linux CI 通过 Node.js 和 Go 的 Wasm 启动器运行 HarmonyOS Go 后端的 `js/wasm` 测试。Gallery 测试需通过 `hdc` 连接 ArkUI 模拟器后单独运行。编译 [HarmonyOS 宿主模板](building.md#harmonyos) 需要 OpenHarmony SDK API 26。

```sh
go tool nsgo test -env GOOS=js -env GOARCH=wasm ./internal/platform/harmonyos \
  -- "-exec=env -i \"PATH=$PATH\" \"$(go env GOROOT)/lib/wasm/go_js_wasm_exec\"" -count=1
go tool nsgo test -target harmonyos -run TestHarmonyOSPages -timeout 10m ./examples/gallery
```

在 Linux 桌面的 Wayland 会话中，用 `NSGO_TEST_GLOBAL_SHORTCUT_PORTAL=<已安装的桌面应用 ID> go tool nsgo test -run TestGlobalShortcutPortalWithPermission ./internal/platform/linux` 验收真实的全局快捷键门户。该 ID 必须有对应的 `.desktop` 条目。在合成器的提示中允许 Ctrl+Alt+K，再让另一个应用获得焦点并按下该快捷键；检查会等待注册成功和快捷键触发。未设置该环境变量时会跳过此项。

Linux 宿主可用 Docker 时，运行 `go tool nsgo test -run '^TestLinuxPackagesNative$' -env NSGO_TEST_LINUX_PACKAGES=1 ./cmd/nsgo -- -timeout=20m`，在一次性 Debian、Ubuntu 和 Arch 容器中检查实际安装。测试下载官方镜像并在容器内安装 GTK 依赖，验证包数据库和已安装文件后卸载包，不使用宿主的包数据库。

## 发布版本

NSGo 提供三种版本渠道：

- **正式版本（`vX.Y.Z`）**：遵循严格的版本发布流程，在 `main` 最新提交上校验更新日志、Android 运行时以及 `test.yml` 的全量检查与测试（包含 Apple 模拟器任务），全部通过后才打标签并发布，适合生产应用与下游库依赖。
- **Nightly 版本（`vX.Y.(Z+1)-nightly.YYYYMMDD`）**：滚动更新近期特性。[Nightly 工作流](https://github.com/nsgo-dev/nsgo/blob/main/.github/workflows/nightly.yml)每天 UTC 00:00 在 `main` 有新提交时自动发布，版本号取最新正式版标签 `vX.Y.Z` 的下一个修订号加上 UTC 日期，附带各平台预编译的 `nsgo` 压缩包与 `checksums.txt`，并标记为 GitHub prerelease，不影响 `latest` 正式版。
- **`main` 提交哈希（`@main` 或 `@<commit>`）**：用于快速尝鲜刚合入的改动，可在下游模块中运行 `go get github.com/nsgo-dev/nsgo@main` 或指定提交 ID（Go 会将其记录为伪版本）。如果在 Nightly 或 `main` 上遇到问题，欢迎携带提交哈希和目标平台[提交 issue](https://github.com/nsgo-dev/nsgo/issues) 及时反馈。

下游项目需要带标签的正式版本，或维护者有可以发布的改动时，NSGo 会按需发布正式版。为下游库请求发布时，请链接依赖的工作，并注明包含该库所需最后一项 NSGo 改动的提交。第一个包含该提交的发布标签，就是该库可以依赖的版本。

维护者在基于最新 `main` 的 `chore/release-X.Y.Z` 分支上运行 `go run ./tools/changelog release X.Y.Z`，在 `CHANGELOG.md` 中为改动写上版本和日期并留出新的 Unreleased 小节。如果 `classes.dex` 和 `classes.jar` 上次重新构建之后，有提交修改了 Android 运行时的 Java 代码或构建输入，它还会用 `gh` 在 `main` 上启动 [Android 运行时工作流](https://github.com/nsgo-dev/nsgo/blob/main/.github/workflows/android-runtime.yml)，等它完成后把构建出的文件写入 `internal/platform/android/runtime/`，由同一个拉取请求提交；这需要 `gh` 已登录并有权运行工作流。如果运行时已经在 `bot/android-runtime` 拉取请求中用 `build.sh` 手动重新构建过，可以加 `-no-runtime` 跳过这一步。维护者把拉取请求合并到 `main` 后，以这个版本运行[发布工作流](https://github.com/nsgo-dev/nsgo/blob/main/.github/workflows/release.yml)：`gh workflow run release.yml -f version=X.Y.Z`。工作流在 `main` 的最新提交上跑完所有检查和测试，全部通过后才为该提交打上 `vX.Y.Z` 标签并发布，失败时版本号不会被占用；发布后这一节从 `CHANGELOG.md` 中移除，`CHANGELOG.md` 只保留尚未发布的改动，已发布的说明见 [Releases](https://github.com/nsgo-dev/nsgo/releases)。

每个版本都附带 macOS、Linux 和 Windows 在 arm64 与 amd64 上预编译好的 `nsgo`，由打标签的提交以 `CGO_ENABLED=0 go build -trimpath ./cmd/nsgo` 构建，`nsgo version` 输出 `vX.Y.Z`。压缩包名为 `nsgo_X.Y.Z_<os>_<arch>.tar.gz`，Windows 为 `.zip`，其中 `<os>` 为 `darwin`、`linux` 或 `windows`，`<arch>` 为 `arm64` 或 `amd64`；每个压缩包的根目录有 `nsgo`（Windows 上是 `nsgo.exe`）、`LICENSE` 和 `README.md`。`checksums.txt` 以 `sha256sum` 的格式列出每个压缩包的 SHA-256，可用 `sha256sum -c checksums.txt` 校验下载的文件。下载地址为 `https://github.com/nsgo-dev/nsgo/releases/download/vX.Y.Z/<asset>`。安装脚本和 Homebrew tap 依赖这些名称，所以它们不会改变。`go run ./tools/release -out <dir> X.Y.Z` 在打了 `vX.Y.Z` 标签的提交的干净检出上构建并校验它们，与发布工作流相同；修改构建过程的拉取请求会运行它，但不发布任何东西。

## NSH

NSGo 把 [Native Shell](https://github.com/longbridge/nsh) 作为设计参考，测试都不依赖它。需要阅读时，将它克隆到仓库旁边，并检出它的最新发行版标签，不要用 `main`：

```sh
git clone https://github.com/longbridge/nsh.git ../nsh
git -C ../nsh checkout "$(git -C ../nsh describe --tags --abbrev=0)"
```

## 下一步

- [代码结构](contributing/codebase.md)：NSGo 的各部分在哪里。
- [提交改动](contributing/changes.md)：一个 pull request 需要什么。
