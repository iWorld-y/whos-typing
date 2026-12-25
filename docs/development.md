# 本地开发与验收

whos-typing 使用 Go 和 MyGo 原生 UI，在一个窗口中运行多个独立的本地 Shell 会话。用户可以直接操作终端，也可以通过 CLI 将命令发送到指定会话。

## 环境与依赖

- 首个验收平台为 macOS，需要可用的桌面会话。
- Go 版本要求为 1.27.3 或更高，依赖版本以 go.mod 为准。
- MyGo 使用原始上游 `github.com/egoist/mygo v0.7.4`，不使用 fork、本地 `replace` 或 go.work 替换。
- 原生终端插件使用 libghostty-vt。开发启动时由 MyGo 获取并校验对应原生库，首次运行需要网络访问；不需要自行编译 Ghostty。

## 构建

在仓库根目录执行 `make build`，构建产物为 `output/whos-typing` 和 `output/whos-typing-cli`。

在 macOS 上执行 `make package`，为当前 Go 架构生成 `output/whos-typing-<版本号>-<架构>.dmg`。镜像包含 GUI、CLI、Skill 和终端原生库。打包使用项目依赖的 MyGo CLI；首次获取依赖或原生库时需要网络连接。应用使用临时签名，尚未经过 Apple 公证。

## 发布

应用版本和 CLI 的 `--version` 都来自 `mygo.json`。从 `v3` 开始使用正整数版本，后续依次为 `v4`、`v5`。修改版本号后，先提交并推送 `master`，保持工作区干净，再执行：

```sh
make release
```

命令检查本地和远端 `master` 是否一致，以及版本标签是否已存在；检查通过后推送 `v<版本号>` 标签。GitHub Actions 使用 macOS ARM runner 构建 DMG，检查版本、架构、签名、Skill 和原生库，运行测试后创建 GitHub Release。手动运行 Release 工作流只构建和上传 Actions 产物，不创建 Release。

## 启动

在仓库根目录执行：

```sh
make run
```

命令先构建应用，再在后台启动标题为 `Who's Typing` 的原生终端窗口。命令返回后可以继续使用当前终端，应用日志追加到 `output/whos-typing.log`。终端采用用户 Shell，键盘输入直接传给当前会话。

## 管理标签页和分屏

标题和标签与 macOS 红绿灯位于同一行。只有一个标签时显示普通标题；多个标签均分扣除系统按钮和间距后的可用宽度，长标题省略显示，悬停可查看完整内容。窗口不显示独立的第二行标签栏或左右滚动按钮。

按 `Cmd+T` 新建标签，按 `Cmd+D` 向右分屏，按 `Cmd+Shift+D` 向下分屏。`Cmd+1` 至 `Cmd+9` 切换当前从左到右对应位置的标签，不存在的位置无操作；`Cmd+9` 不特殊映射为最后一个。新标签追加到末尾，关闭中间标签后，后续标签的位置前移，ID 不变。快捷键不会作为输入发送给 Shell，在 Agent 控制和搜索框聚焦期间仍可使用。

默认标题为 `username@hostname:/path`，使用标签内最后选中窗格最近确认的上下文；页面不显示 ID 或位置编号。本地 zsh、bash、fish 在提示符阶段更新上下文，已接入的远端 Bash 使用远端信息。未接入的 SSH 仍保留最近确认值，不能仅凭标签标题确认远端身份；已接入远端状态未知时会注明状态未知，不发送探测命令。

在标题或标签上点击鼠标右键，可以关闭该标签或该页最后选中的窗格。终端区域保留原有右键菜单。拖动分隔线可调整比例，窗格可以继续分屏；切换标签恢复该页最后选中的存活窗格。

GUI 创建后会聚焦新会话。关闭窗格只结束该窗格的会话；关闭标签页会结束该页的全部会话。其他会话继续运行。最后一个会话结束后，窗口关闭并退出应用。

新会话使用用户登录 Shell 和用户目录，不复制现有会话的目录修改、环境变量或 SSH 连接。后台标签页继续读取输出并维护各自的控制权计时。新增会话启动失败时，现有会话和布局不变。

## 搜索当前窗格

`Cmd+F` 打开当前窗格的搜索栏，搜索当前屏幕和仍保留的滚动历史。搜索为字面匹配，忽略 ASCII 字母大小写；自动换行不阻断连续文本匹配。替代屏幕中只搜索当前全屏程序可用的内容，不搜索其他窗格、已淘汰历史或已关闭会话。

搜索栏显示搜索进度、无结果或当前序号与总数，并高亮匹配项。首次定位最新结果；输入框中的 `Enter` 或搜索打开时的 `Cmd+G` 查找更早结果，`Shift+Enter` 或 `Cmd+Shift+G` 查找更新结果，超过边界后循环。上下箭头按钮提供相同导航。

`Esc` 关闭搜索、清除高亮并恢复终端焦点，不强制滚动到底部。切换窗格或标签会关闭原搜索界面，但各窗格保留自己的搜索词；再次打开时重新计算结果。搜索输入和粘贴不会发送到 Shell，也不改变控制权或 Agent 空闲计时。命令继续运行，搜索结果随输出更新。搜索不会改变 CLI `session read` 的截断和重复行压缩规则。

## 发现和创建会话

```sh
./output/whos-typing-cli session list --json
./output/whos-typing-cli session current --json
SESSION_ID='将返回的 session_id 填入这里'
./output/whos-typing-cli tab new --json
TAB_ID='将返回的 tab_id 填入这里'
./output/whos-typing-cli tab rename --tab "$TAB_ID" '构建'
./output/whos-typing-cli --session "$SESSION_ID" session split --direction right --json
./output/whos-typing-cli --session "$SESSION_ID" session split --direction down --focus --json
./output/whos-typing-cli --session "$SESSION_ID" session focus
```

列表返回每个会话的 `session_id`、`tab_id`、`tab_title`、Shell 标题和控制状态，并报告当前会话及 `window_focused`。当前会话是最后选中的终端；窗口失去前台焦点或操作工具栏时保留该选择。处理「这个会话」时，先查询一次当前会话，再用返回的 ID 执行整组操作。

新服务的 `session_id` 使用 `session_01`、`session_02` 等格式，`tab_id` 使用 `tab_01`、`tab_02` 等格式。两组十进制序号独立递增，数字部分至少两位；超过 99 后使用 `session_100`、`tab_100` 等格式。标识与标题和位置无关，CLI 按完整 ID 精确匹配，不接受截取的前缀、缺少补零的写法或 `Cmd+数字` 的位置。关闭对象或正常重启后不会复用已分配标识。

两个序列的高水位保存在 `os.UserConfigDir()` 下的 `whos-typing/id-sequences`，macOS 通常为 `~/Library/Application Support/whos-typing/id-sequences`。文件不随 socket 清理而删除，也不包含终端内容。新状态文件损坏或写入失败时，创建操作会报错；删除或回退计数会破坏 ID 不复用的保证。未发布版本的旧 `id-high-water` 与新标识格式互不重合，新程序不会读取或覆盖该文件。

`tab rename` 根据稳定 `tab_id` 重命名，拒绝空白名称。重命名不改变焦点，人工名称不会被 Shell 标题、目录或窗格切换覆盖；名称保留至标签关闭。GUI 和 CLI 的 `tab_title` 使用同一名称。

CLI 创建默认不改变标签页或终端焦点，指定 `--focus` 才聚焦新会话。创建结果返回新 `session_id` 和 `tab_id`。如果创建响应丢失，不要自动重试；先检查会话列表。

只有一个存活会话时可以省略 `--session`。存在多个会话时，执行、读取、控制、接入、分屏和聚焦必须指定会话 ID。未知或已关闭的 ID 不会回退到其他会话。新 CLI 会先在同一连接上确认窗口支持多会话；不兼容时拒绝操作并提示升级窗口。旧 GUI 若已支持多会话，新 CLI 仍可原样使用它返回的完整长 ID，不会截短；重启后原会话已结束，其旧 ID 不会映射到新会话。

## 使用 CLI 执行命令

先启动 GUI，再在另一个终端执行：

```sh
./output/whos-typing-cli 'pwd'
./output/whos-typing-cli 'cd /tmp'
./output/whos-typing-cli 'pwd'
```

CLI 将一个字符串交给绑定的 Shell，窗口会显示命令和输出。命令完成后，CLI 输出同一终端会话中的命令结果，并返回命令的退出状态。示例中的第二条 `pwd` 使用前一条命令设置的工作目录。

当前支持 fish、zsh 和 bash。其他 Shell 仍可在 GUI 使用，但 CLI 会报告不支持。GUI 尚未启动、Shell 正忙、有人工输入尚未提交，或程序无法确认终端空闲时，CLI 会报告原因并以非零状态退出。

终端将标准输出和标准错误合并，CLI 返回的是这一路终端输出，可能包含换行转换和终端控制序列。fish 的 CLI 输出会过滤目录更新序列 OSC 7，包括命令主动打印的相同序列；GUI 仍会处理该序列。后台进程与当前命令共用终端时，输出可能混在一起，注入命令的短暂时段也可能隐藏后台文字输出。

通过 CLI 发送命令或自动接入输入时，终端将调用方视为 Agent，手工运行 CLI 也使用相同规则。Agent 持有控制权期间，GUI 暂停普通键盘和粘贴输入，Ctrl+C 仍可用于中断前台命令。CLI 自身断开时，GUI 中已启动的命令不会因此自动停止。

通信使用当前用户私有的本地 Unix socket。运行时会在私有目录中临时保存命令和捕获的输出，正常结束后删除；进程异常终止时，临时文件可能保留在 `/tmp/whos-typing-<用户 ID>`。

zsh 和 bash 通过 `source` 执行命令，fish 在当前 Shell 中通过 `eval` 执行。依赖脚本上下文的命令可能与直接键入不同；如果 Shell 退出时未发出完成标记，CLI 会报告命令未完成。用户配置移除提示符钩子后，已完成的命令仍返回结果，但后续 CLI 请求可能被拒绝。

多个会话时，在命令前添加 `--session "$SESSION_ID"`。可以用 `--` 结束顶层选项，例如 `./output/whos-typing-cli --session "$SESSION_ID" -- '--help'`。会话刚启动时，如果 Shell 尚未到达空提示符，CLI 会拒绝执行并报告尚未就绪。

## 切换终端控制权

Agent 控制期间，终端显示蓝色粒子效果，顶部中央的半透明毛玻璃胶囊显示「agent 正在控制」和「接管」。点击「接管」后，人类立即取得输入控制权；已经开始的命令继续运行，可以由人类与前台程序交互或按 Ctrl+C。接管期间，胶囊显示「人类正在控制」和「交还 Agent」；新的 CLI 命令和自动接入输入会被拒绝，`session read` 仍可读取终端内容。

人类完成操作后，点击「交还 Agent」。如果终端有未提交输入、前台程序仍在运行或状态无法确认，先完成输入并等待空提示符。手动接管不会因空闲自动失效，也不能由 CLI 的交还请求解除。

远端 Bash 退出或提示符钩子失效后，旧请求可能仍在等待，或者已经超时并报告结果未知。确认当前窗格已回到目标交互式 Bash 的空提示符，再按以下步骤恢复：

1. 点击「接管」，保留当前窗格和 SSH 连接。
2. 点击「恢复远端接入」，核对确认框中的会话和标签页，并确认放弃旧请求的等待。
3. 点击「确认接入」，等待新握手完成后再执行命令。

恢复会结束旧请求的等待，已标记为未知的业务结果仍为未知。程序不会重放命令、发送 Ctrl+C 或关闭 SSH；当前目录和 Shell 变量保持不变。未提交输入或仍在发送的命令字节会阻止恢复。取消或确认期间出现新输入、输出、目标关闭时，不发送接入命令；新握手失败时仍保留人类控制，可在核对提示符后再次恢复。自动允许设置不会跳过恢复确认。

启用括号粘贴的终端会把整段粘贴标记为输入，粘贴内部的换行不再分别计为命令提交；未按回车提交的内容仍会阻止交还。

Agent 命令结束后，连续 60 秒没有新命令时，终端自动将控制权交给人类。后台服务是否继续运行不影响计时。自动交还后，下一次 CLI 执行可在终端空闲且没有未提交输入时重新接管。Agent 也可以在命令结束后主动交还：

```sh
./output/whos-typing-cli --session "$SESSION_ID" session release
./output/whos-typing-cli --session "$SESSION_ID" session status
```

`session status` 输出 `agent`、`human` 或 `human_takeover`，分别表示 Agent 控制、人类可自动让出控制权、以及人类手动接管。`session status` 和 `session read` 不获取控制权，也不重置空闲计时。远端命令超时或断开后，如果命令是否结束无法确认，程序不会据此自动交还；需要时可手动接管。

结构化诊断使用 `./output/whos-typing-cli --session "$SESSION_ID" session status --json`。返回字段如下：

| 字段 | 含义 |
| --- | --- |
| `session_id` | 本次查询绑定的会话 ID |
| `identity` | 远端身份快照及采集通道 |
| `control` | 当前控制方，与文本状态一致 |
| `remote` | `none`、`attaching`、`ready` 或 `not_ready` |
| `unknown_result` | 当前会话是否仍存在结果未知的记录，恢复接入不代表旧业务结果已确认 |
| `suggested_action` | 当前状态下建议执行的动作，没有待处理动作时为 `none` |
| `diagnostics_available` | 窗口是否支持结构化诊断 |

连接未提供诊断的旧窗口时，JSON 仍返回控制方，并以 `diagnostics_available: false` 和说明文本表明其他字段不可用。不要将缺失字段当作远端已就绪。

## 识别远端主机和执行前校验

`session list --json`、`session current --json` 和 `session status --json` 包含 `identity`。身份包含 `channel`、`status`、可获得的 `hostname`、接口地址数组 `ips`、`user` 和 `cwd`。同一主机上的每个窗格仍有独立的 `session_id`。标题和焦点只用于界面展示和导航。

| 通道 | 发现与校验 |
| --- | --- |
| `managed_ssh` | 受管 Bash 启动时采集身份。每次受保护执行经独立控制通道在目标 Bash 实时采集。 |
| `remote_attach` | 已接入的交互式 Bash 通过提示符报告主机名、用户名和目录；接口 IP 在接入与实时校验时采集，普通提示符复用最近的列表。 |
| `local` | 本地 Shell 或尚未接入的 SSH 窗格的远端身份为 `unknown`。此通道拒绝 `--expect-host`。 |
| 独立 `ssh run` | 在同一次远端请求内校验后再执行。受保护执行需要远端有 `sh`、`awk` 和 `base64`，登录 Shell 可以是 fish。`ssh status` 只报告复用连接，不提供 Bash 身份或会话 ID。 |

三个身份查询都只读，即时返回。`list/current` 将可用身份标为 `cached`；`status` 可以返回最近一次仍适用的实时观测 `verified`。实时观测本身可能与调用方期望不符，应以受保护执行的返回结果为准。新观测取代核验快照时回到 `cached`，连接或绑定失效时清空旧身份并返回 `unknown`。

```sh
./output/whos-typing-cli --session "$SESSION_ID" --expect-host db-01 'pwd'
./output/whos-typing-cli --session "$SESSION_ID" --expect-host 192.0.2.10 --async --json 'pwd'
./output/whos-typing-cli ssh --config ./ssh.conf run --expect-host db-01 db-alias 'pwd'
```

主机名按完整名称或第一段做大小写无关匹配，IP 按地址精确匹配。实时核验超时、不符或不可用时拒绝业务命令，异步请求也不会获得命令 ID。协议版本仍为 2，窗口通过 `hello.host_identity` 声明能力。旧窗口收到受保护执行请求时，CLI 会在发送命令前提示升级。主机名和 IP 用于防止选错主机，SSH 连接仍须通过主机密钥验证；独立和受管 SSH 继续禁止复用失败后直连。

## 自动接入设置

点击标题栏的「设置」，开启或关闭「自动允许 Agent 接入远端 Shell」。默认关闭；开启后，后续 `attach --remote --shell bash --auto` 请求包含首次接入都不再弹确认框。设置成功保存后立即生效，应用重启后保留；关闭设置不影响已建立的接入，已打开的确认框仍需按原流程处理。

开启前应确认目标已经登录交互式 Bash。应用无法仅凭本地 PTY 可靠识别所有远端密码提示或服务器身份，自动允许只跳过人工审批，不会验证远端身份。目标绑定、人工输入、前台进程组和申请期间终端变化检查仍然有效；人类主动接管后，Agent 不能靠此开关抢回控制权。

偏好保存在 `os.UserConfigDir()/whos-typing/settings.json`，不包含终端内容或凭据。保存失败时提示原因并保持原有效值。配置损坏时保留原文件、显示错误并关闭自动允许，不自动覆盖文件。

## 读取会话内容

启动 GUI 后，在另一个终端执行：

```sh
./output/whos-typing-cli --session "$SESSION_ID" session read
```

命令返回绑定会话的终端屏幕和已保留滚动历史的文本。结果会移除开头和末尾的换行符，最多返回末尾 10000 个 Unicode 字符。中间的换行和空格计入字符数；不足 10000 个字符时返回已有内容。返回的是终端文本快照，不包含颜色等显示样式，也不保证覆盖整个会话历史。

末尾连续多行完全相同时，如果合并后的表达更短，会将它们合并为 `内容 (重复 N 行)`，其中 `N` 为原有的总行数。压缩发生在字符截取之前，其他位置的重复内容不受影响。

全屏程序使用替代屏幕时，快照只能读取程序绘制到当前屏幕的内容；程序没有输出到终端的屏外内容无法读取。可以在 GUI 中翻页或放大窗口，再读取当前画面。

读取不会向终端发送输入，命令运行期间或进入远端会话后也可以使用，无需先接入远端 Bash。

## 向前台程序粘贴文本

```sh
printf '%s\n' 'SELECT 1;' 'SELECT 2;' |
  ./output/whos-typing-cli --session "$SESSION_ID" session paste --stdin
```

`session paste` 要求完整会话 ID。它读取不超过 64 KiB 的 UTF-8 文本，保留缩进、空行和末尾换行，不追加 Enter。可用于本地和 SSH 窗格，无需接入远端 Bash。

多行文本只有在能确认本次使用括号粘贴且输入状态可信时才可直接发送。模式关闭或未知时，CLI 会在目标窗格预览全文并提示换行可能立即提交。如果无法确认前台程序可接收输入，单行也需要在目标窗格确认。确认只适用于本次请求。目标有新终端输入或输出、状态变化、关闭，或请求被取消时，应重新核对目标后再操作。已知密码提示、未提交人工输入和人类手动接管会阻止发送。

CLI 使用直接文本粘贴。若前台程序还启用了主动读取剪贴板的协议，多行请求仍要求确认。CLI 不会暂存可由程序稍后读取的内容。

「已发送粘贴」只表示文本已写入终端连接。使用 `session read` 查看窗格当前输出。状态未知时先查看原窗格，避免重复粘贴。

## 接入远端 Bash

GUI 通过 SSH 等方式进入远端交互式 Bash 后，可以手动接入当前会话。接入前，确认 GUI 显示的是目标服务器的 Bash 提示符，且没有尚未提交的输入。不要在堡垒机菜单、密码提示或其他交互程序中执行接入命令。

1. 在另一个终端运行 `./output/whos-typing-cli --session "$SESSION_ID" attach --remote --shell bash --auto`，保持该命令运行。
2. 自动允许关闭时，在确认框核对会话 ID 和标签页 ID。必要时点击「查看目标」，确认目标 Bash 空提示符后点击「确认接入」。自动允许开启时没有确认框，窗口直接通过同一输入队列发送接入命令。
3. 等待 CLI 显示「远端 Bash 已接入」。随后可在另一个终端运行 `./output/whos-typing-cli --session "$SESSION_ID" 'pwd'` 等命令，命令在已接入的远端 Shell 中执行。

自动接入先等待目标窗格连续静默 500ms，默认最多等待 3s。使用 `--wait-stable 5s` 可延长等待上限，使用 `--wait-stable 0` 或 `--wait-stable 0s` 可关闭等待。等待期间目标窗格的新输出会重新计时，其他窗格的刷新不影响本次接入。确认开始后，目标出现新输出、人工输入或可观测的前台变化时，本次接入失效。请重新核对提示符再发起接入。

使用 `attach --remote --shell bash --auto --json` 可读取最终结果。标准输出返回单个 JSON 对象，包含 `success`、`session_id` 和 `message`。失败时退出码非零，另外提供 `reason` 和 `suggested_action`。原因分别为 `human_input`（人工输入）、`terminal_output`（目标有新输出）、`foreground_busy`（前台切换、接管或输入占用）和 `unknown`（原因无法确认）。确认及手动接入说明写入标准错误。没有解析出目标时，`session_id` 可为空。

旧窗口沿用原接入流程并提示无法稳定等待。若显式指定正数等待上限，CLI 会提示升级窗口。取消或断连后，若接入命令可能已发送，请先检查目标窗格的接入状态。

也可以运行 `./output/whos-typing-cli --session "$SESSION_ID" attach --remote --shell bash` 使用手动方式。CLI 会输出一次性接入命令，由用户将完整命令粘贴到远端 Bash 空提示符并执行。

每个远端会话需要接入一次。接入命令会在当前远端 Shell 中设置提示符和退出钩子，不修改 Shell 配置文件。当前远端接入仅支持 Bash；需要交互输入的程序仍应在 GUI 中操作。

接入的 Bash 退出并发出有效退出通知时，CLI 会及时结束等待。缺少命令结束标记时，结果仍为未知，不能把 Shell 退出码当作业务命令完成证据。退出钩子被覆盖、`exec` 或不可捕获的退出仍可能无法通知；确认已经回到目标 Bash 空提示符后，使用「恢复远端接入」。共享 Shell 会保留 `set -e` 等选项，失败命令可能使嵌套 Bash 退出到仍存活的外层 Shell。

远端会话退出后可以继续使用本地 CLI。如果经过堡垒机菜单返回本地 Shell 后 CLI 仍报告终端未就绪，确认 GUI 已显示本地 Shell 的空提示符，再按一次回车，然后重新执行 CLI 命令。

发送命令前，确认 GUI 仍处于预期的远端 Shell。程序会对可观察到的断线或菜单输出保守处理，但 SSH 连接发生变化且终端尚无输出时，无法仅凭终端流可靠识别目标；此时命令可能被随后出现的前台程序接收。

远端提示符出现后，如果后台程序继续输出，或分屏调整终端尺寸导致提示符重绘，CLI 可能报告远端状态未知。确认 GUI 仍显示目标服务器的空提示符；如果 Agent 仍持有控制权，先点击「接管」，或在允许时使用 `session release` 交还控制权。然后按一次回车，再执行 CLI 命令；手动接管后需先点击「交还 Agent」。也可以重新接入。

## 超时后追踪同一条命令

同步执行仍输出原始终端内容并返回命令退出码。用 `--timeout 30s` 限制本次等待。新窗口受理后先返回 `command_id`，同步等待超时会在标准错误中显示该 ID 和后续命令。也可以直接异步提交。

```sh
./output/whos-typing-cli --session "$SESSION_ID" --async --json 'sleep 3; (exit 7)'
COMMAND_ID='填入受理时返回的 command_id'
./output/whos-typing-cli command status "$COMMAND_ID" --json
./output/whos-typing-cli command wait "$COMMAND_ID" --timeout 30s --json
```

`status` 和 `wait` 只读，返回命令 ID、实际会话 ID、状态、从受理到当前或结束的毫秒数、退出码和必要提示。没有命令输出。窗口仍可显示输出，`session read` 提供会话快照。查询不获取控制权，也不切换焦点。

- `running` 表示已受理，尚未收到终态证据，可能还在输入队列中。`wait_timeout: true` 只说明此次等待超时，可以继续等待同一 ID。
- `completed` 表示收到匹配的完成通知，`exit_code` 保留实际值，包括非零值。仅凭 130 等数字不推测是否收到信号。
- `interrupted` 表示排队请求已取消且确认未发送。`unknown` 表示失去可靠完成证据。两者退出码均为 `null`，不可根据提示符或会话重新就绪推断成功。
- `command status` 查询成功返回 0。`command wait` 完成时返回原退出码，本次等待超时、中断、未知或查询失败时返回 1，请结合 JSON 判断。新版追踪请求不指定等待时间时单次等待上限为 24 小时。

受管 SSH 使用独立通道中与请求匹配的 `DONE`。通道断开、Bash 退出或关闭会话时，已发出但缺少通知的命令记为未知。本地 Shell 和传统远端 Bash 只能尽力追踪，依赖当前绑定的开始标记和 `E:<code>`。检测到钩子失效、提示符缺少结束标记、断线或人工恢复放弃追踪时记为未知。钩子完全静默时可能继续显示运行中。不要自动重跑，必要时人工核对。

记录仅在窗口进程内保留，跨会话共享，运行中的记录不淘汰，终态按结束先后保留最近 256 条。关闭窗格后仍可查到所属会话和关闭说明。窗口退出、记录淘汰或 ID 无效时不能再查到结果。协议版本仍为 2，`hello.command_tracking` 标明能力。旧版窗口仍支持原同步执行，追踪操作需升级。

执行 `python3 scripts/test-ssh-managed.py --lifecycle` 可用临时本机 sshd、独立复用连接、无窗口工作区和真实 CLI 验证超时后仅执行一次、异步、关闭及断线。此模式无需桌面焦点。

## 通过 ZMODEM 传输单个文件

已接入的交互式远端 Bash（`remote_attach`）支持单文件 ZMODEM 上传、下载及两台远端会话之间的本机内存复制。不新建 SSH 连接，不依赖 SFTP 或外部存储，也不修改受管 SSH（`managed_ssh`）组件协议。

```mermaid
flowchart LR
    A["CLI 或窗格发起"] --> B["绑定会话与实时身份核验"]
    B --> C["两端预检与 0700 临时目录"]
    C --> D["先启接收端等待合法 ZRINIT"]
    D --> E["再启发送端经安全过滤双向转发"]
    E --> F{"源稳定且独立 SHA-256 一致"}
    F -->|是| G["同文件系统原子发布"]
    F -->|否| H["保留原文件并报未发布"]
    G --> I["按 dev/ino 定向清理并报告结果"]
    H --> I
```

### 依赖与权限

| 方向 | 中转路径 | 发送端工具 | 接收端工具与原语 | 所需权限 |
| --- | --- | --- | --- | --- |
| `file upload` | `local_sz -> remote_rz` | 本机 `sz`/`lsz` | 远端 `rz`/`lrz`、SHA-256 工具、`python3` 或 GNU `ln -T`/`mv -T` | 读取本地普通文件；远端目标父目录可进入可写、可建 `0700` 临时子目录并原子发布 |
| `file download` | `remote_sz -> local_rz` | 远端 `sz`/`lsz`、SHA-256 工具 | 本机 `rz`/`lrz` | 读取远端普通文件；本地目标父目录可写、可建 `0700` 临时子目录并原子发布 |
| `file copy` | `源会话(sz) -> 本机内存 -> 目标会话(rz)`（本机不落盘） | 源会话 `sz`/`lsz`、SHA-256 工具 | 目标会话 `rz`/`lrz`、SHA-256 工具、`python3` 或 GNU `ln -T`/`mv -T` | 读取源端普通文件；目标父目录可进入可写、可建 `0700` 临时子目录并原子发布 |

- macOS 本机可通过 Homebrew 安装 `lrzsz`（提供 `sz`/`rz`）。GUI 除 `PATH` 外还会检查 `/opt/homebrew/bin`、`/usr/local/bin`、`/usr/bin`、`/bin` 等受信任目录，缺失时明确指出端点，不代装软件也不自动提权。
- 仅支持单个普通文件（含空文件）；拒绝目录、特殊文件、文件名位置的符号链接以及同一主机上的同文件误写。
- 大小边界随工具版本受 ZMODEM 32 位偏移限制：任一端为 `lrzsz 0.12.x` 或版本未知时上限为 2 GiB - 1（2,147,483,647 字节），双端均为 `0.13.x` 时上限为 4 GiB - 1；超限在预检阶段拒绝，不截断后报成功。

### CLI 用法与输出约定

```sh
./output/whos-typing-cli --session "$SESSION_ID" --expect-host app-01 file upload ./app.bin /srv/app.new
./output/whos-typing-cli --session "$SESSION_ID" --expect-host app-01 file download /srv/app.new ./app.bin
./output/whos-typing-cli file copy --from "$SRC_ID" /srv/app.new --to "$DST_ID" /srv/app.new --expect-from-host app-01 --expect-to-host app-02
./output/whos-typing-cli --session "$SESSION_ID" file upload --overwrite --json ./app.bin /srv/app.new
```

- 单端上传下载必须指定完整 `--session ID`，本地相对路径按 CLI 当前工作目录转为绝对路径，远端必须为绝对文件路径且不含 `..` 或控制字符。
- `file copy` 必须使用 `--from ID SOURCE --to ID DEST` 指定两个不同的完整会话 ID，并可用 `--expect-from-host`、`--expect-to-host` 核验两端主机。
- 协议版本仍为 2，窗口通过 `hello.zmodem_transfer` 声明能力，并在同一控制连接受理 `file.transfer`；旧窗口拒绝传输并提示升级。
- 阶段与字节进度写入标准错误（按源文件有效偏移计数，不累加线路转义与重传）；`--json` 时标准输出仅输出一份最终 JSON。
- 仅在 `publish_status` 为 `published` 且 `cleanup_status` 为 `cleaned` 或 `not_needed` 时返回退出码 `0`。参数非法返回 `2`。已发布但清理异常返回 `1`，同时保留已发布的 SHA-256 凭据并提示仅检查残留临时目录。

### GUI 窗格传输与安全约束

- 在新版窗口完成远端 Bash 接入后，在提示符输入 `rz` 并回车，选择本地文件。默认上传到远端当前目录，保留原文件名。
- 输入 `sz '目录/a b.txt'` 并回车，选择本地保存位置。相对路径基于该窗格的远端工作目录。跨到上级目录时请写绝对路径。也可单独输入 `sz`，选好保存位置后补全远端源路径。
- 命令入口仅在本次接入的交互式 Bash 中生效。若已有同名别名或函数，原定义保留，请使用标签右键菜单。
- 标签右键菜单仍提供「上传文件…」和「下载文件…」。核对远端身份和两端路径后再确认，默认不覆盖。取消选择或确认后可继续输入命令。只登录堡垒机、尚未接入远端 Bash 时，请勿直接输入 `rz` 或 `sz`，远端工具可能停在等待握手的状态。
- 上传或下载成功后，提示从完成时起显示 10 秒，可提前关闭。点击或切换标签不会重新计时。失败、结果未知和清理异常的提示不会自动消失。
- 远端输出中出现类似 ZMODEM 握手的数据时，如果没有对应的已发起传输请求，窗口不会自动读取、写入本地文件或执行对端命令；协议过滤器在转发前拦截 `ZCOMMAND`、`ZSTDERR`、多文件、路径穿越及坏 CRC 帧。
- 传输期间锁定相关会话，暂停空闲自动交还；普通按键、粘贴和并发 CLI 命令被拒绝且不混入协议字节，文件字节不进入终端画面、滚动历史、搜索、快照或命令输出。
- 人工点击「接管」立即停止双向自动转发并保留人工控制权，不向被接管端补发取消序列、Ctrl+C 或清理命令；若远端仍在等待，需在终端核对前台程序或使用「恢复远端接入」。

### 未知结果与清理异常核对步骤

1. 若 `publish_status` 为 `unknown`（发布命令发出后断线或丢失回执）：切勿自动重试或删除目标文件；登录目标终端运行 `ls -la -- <目标路径>` 与 `sha256sum -- <目标路径>`（macOS 为 `shasum -a 256`），与结果中返回的 `source_sha256` 和 `file_bytes` 逐项比对。
2. 若 `cleanup_status` 为 `failed` 或 `unknown`：仅针对结果 `cleanup.temp_path` 与 `cleanup.request_id` 对应的单个临时目录核对并清理，切勿使用通配符删除其他目录或触碰已发布的目标文件。
3. 若传输中途取消、断线或超时导致目标会话提示符未恢复就绪，先在 GUI 点击「接管」核对远端前台程序，再回到 Bash 空提示符并使用「恢复远端接入」。

## 检查

```sh
GOWORK=off go list -m -json github.com/egoist/mygo
CGO_ENABLED=0 GOWORK=off go build ./...
GOWORK=off go vet ./...
GOWORK=off go test ./...
openspec validate --specs --strict
```

依赖信息中的 `Path` 应为 `github.com/egoist/mygo`，`Version` 应为 `v0.7.4`，不得出现 `Replace`。该版本已提供搜索与自定义标题栏接口，无需为本次功能升级。darwin-arm64 配套原生库 SHA-256 为 `6f385d3221f8c776ba40530db9baf8c71478907897959849896eeb0ddbf16b41`，以依赖内清单为准。代码提交前使用 `gofmt` 格式化修改的 Go 文件。

## 交互验收

在真实窗口中按顺序检查：

1. 启动后直接输入 `echo mvpx`，按退格删除 `x`，再按回车。预期输出 `mvp`，并能继续输入。
2. 输入 `printf 'begin\n'; sleep 2; printf 'end\n'`。预期先看到 `begin`，命令结束时再看到 `end`。
3. 执行 `cd /tmp` 与 `pwd`。预期目录保持为系统实际解析的临时目录。
4. 执行 `export WT_MVP=ok` 与 `echo "$WT_MVP"`。预期输出 `ok`。
5. 执行 `sleep 60`，按 Ctrl+C。预期等待被中断，随后能执行 `echo resumed`。
6. 在仅有一个会话时执行 `exit`。预期窗口关闭且应用进程结束。
7. 重新启动，记录 Shell PID，再关闭窗口。fish 使用 `echo $fish_pid`，zsh/bash 使用 `echo $$`。预期应用及该 Shell 结束。

## 退出与启动失败

关闭窗口会结束所有终端会话。Shell 自行退出只关闭对应窗格，最后一个会话退出后应用结束；本版没有后台常驻或会话恢复。用户主动脱离会话的后台进程不在应用管理范围内。

若构建失败，查看终端输出。若原生库加载或 Shell 启动失败，应用会向标准错误输出原因并以非零状态退出；使用 `make run` 启动时，查看 `output/whos-typing.log` 以区分依赖下载、动态库加载和 Shell 路径错误。`make run` 返回成功只表示构建完成并发起了后台启动，不表示窗口已成功打开。失败验证应只修改测试进程的环境，不修改用户 Shell 配置。

## 验证记录

2026-10-30 在 macOS arm64、Go 1.27.3 下验证：

- 主会话独立核对 MyGo 版本和校验和，确认没有本地替换；格式、构建、vet 与单元测试通过。
- 通过 MyGo 自动化输入路径在真实窗口中验证退格编辑、执行命令、持续输出、工作目录和环境变量保留、Ctrl+C。主会话已回读验收截图。
- 执行 `exit` 后应用与默认 fish Shell 均退出。
- 通过测试进程的 `MYGO_GHOSTTY_VT` 和 `SHELL` 分别指向不存在的路径，验证失败原因输出和退出码 1。
- 单次启动确认窗口处于前台且终端节点聚焦；点击系统关闭按钮后应用和直接 Shell 进程均结束。
- 系统键盘注入路径存在待排查问题：System Events 输入的空格和回车未生效，官方 MyGo v0.7.3 终端示例也复现。独立 Cocoa 控件收到了对应按键事件，但当前输入法组合态仍可能影响 MyGo 的处理，尚不能确定根因。自动化文本输入路径的成功不能替代系统键盘验收，本版尚未完成全部交互验收。

本次检查将 Go 模块缓存和构建缓存放在 `/private/tmp` 下。GUI 验证使用上游自动化插件，只在 `e2e` 构建标签下启用；正常构建不包含该测试入口。

同日新增 CLI 后，独立执行 `make build`、`go vet ./...`、`go test ./...` 和 `go test -race ./internal/shell ./internal/control`，均通过。真实 fish 窗口验证了命令与输出显示、退出状态、二进制输出、未提交输入保护、前台 Ctrl+C，以及窗口关闭时 CLI 的错误返回。双向验证中，GUI 切换目录后 CLI 能读取新目录，CLI 设置变量后 GUI 能读取该变量。zsh 和 bash 的窗口验证覆盖了输出、退出状态和 Shell 退出。

Ctrl+C 的早期自动化测试曾有两次失败，当时没有记录发送按键时的焦点。后续在确认窗口和终端焦点后复验通过；窗口处于后台时，自动化工具可能返回成功但不会将按键送到终端，不能据此判断实际键盘行为。

```sh
CGO_ENABLED=0 GOWORK=off go build -tags e2e -o /tmp/whos-typing-e2e ./cmd/whos-typing
MYGO_AUTOMATION=/tmp/whos-typing-e2e.sock /tmp/whos-typing-e2e
```

自动化协议见上游 MyGo 的 `docs/plugins/automation.md`，可读取窗口、发送键盘事件和捕获窗口画面。本次原生库取自官方发行文件并核验 SHA-256，使用 `MYGO_GHOSTTY_VT` 指向临时文件，不修改用户缓存。

2026-11-02 在 macOS arm64、Go 1.27.3 下验证 Agent 控制权：

- 在临时 HOME、独立控制 socket 和测试窗口中，验证 CLI 获取控制权、人工接管正在等待输入的命令、命令继续接收人工输入、人工操作后交还、空闲 60 秒自动交还、再次获取控制权及主动交还。自动化路径不能代替物理键盘验收。
- 在深色终端检查粒子效果、文字和位于底部的提示符；确认框通过本地嵌套 Bash 触发并取消，未连接真实远端。界面测试另行验证确认框位于 Agent 效果上方。
- 760 × 448 DIP 测试窗口的动画稳定运行后，`ps` 两次单点 CPU 样本分别为 3.9% 和 5.3%；这是当前机器上的观察值。软件渲染时使用较少粒子和 15 帧每秒的绘制路径。
- 全量测试、竞争检查、`go vet`、构建和 OpenSpec 严格校验通过。测试使用已校验的上游原生库；fish、zsh、bash 和滚动视图相关测试均实际运行。

同日检查顶部悬浮胶囊时，使用临时 HOME、独立 zsh 和专用 socket 启动测试窗口。浅色和深色终端中均核对了胶囊位置、接管、交还、失败提示及覆盖首行文字时的快照；终端区域没有因胶囊出现而缩小。全量测试、`internal/app` 竞争检查、`go vet` 和构建通过；设置上游原生库后，4 项原生终端测试及滚动视图测试均实际运行。

本次窗口检查使用 MyGo 自动化输入，未验证物理键盘或连接真实远端 SSH。60 秒自动交还的真实窗口验证见上次记录，本次未重新等待计时。

同日使用 MyGo v0.7.4 复核毛玻璃胶囊。隔离窗口覆盖浅色和深色终端、粒子背景、前台命令接管与输入、交还失败提示、重新交还及主动释放；2 倍分辨率预览还检查了深浅系统主题和文字垂直位置。交互检查要求测试窗口处于前台，未操作已有会话。

在同一台 macOS arm64 机器上，分别运行旧样式和毛玻璃样式，动画稳定后的 5 次 `ps` CPU 样本中位数为 4.7% 和 6.5%。这是短时观察，不是性能基准；未测量 GPU。全量测试、`internal/app` 竞争检查、`go vet`、构建和 OpenSpec 严格校验通过；测试使用校验过的上游原生库，原生终端与滚动视图测试实际运行。本次未验证物理键盘或真实 SSH，也未重新等待 60 秒自动交还。

2026-11-03 在 macOS arm64、Go 1.27.3 下验证多会话。测试使用临时用户目录、独立 Shell 和仅供 `e2e` 构建使用的独立控制 socket，没有操作已有窗口或 SSH 会话。

- 使用已校验的上游 libghostty-vt 执行全量测试、`internal/app`、`internal/control`、`internal/shell` 的竞态检查和 `go vet`。fish、zsh、bash、原生终端及滚动视图测试实际运行。
- 在隔离窗口验证标签编号、快捷键创建、嵌套四窗格、背景创建、焦点保持、标签重命名和 Shell 标题隔离。分别检查四个窗格的命令结果及 Agent 控制胶囊，并在真实窗口拖动分隔线；UI 测试核对拖动后的终端尺寸、窄窗格接管和右键关闭。
- 两个会话分别经过 60 秒空闲交还；其中一个位于隐藏标签页。另验证人工接管不改变其他会话、隐藏标签页持续输出、并发命令输出隔离及超时后的结果未知。远端接入使用本地嵌套 Bash 模拟，分屏后确认原会话保留连接，新窗格使用独立本地 Shell；没有连接真实 SSH。
- MyGo 自动化路径验证键盘输入、中文文本提交、滚动、未提交输入保护和关闭标签页后的 Shell 回收。独立 UI 测试使用模拟剪贴板和输入法组合事件验证粘贴及跨会话组合输入；没有验证物理键盘、系统剪贴板或系统输入法的实际组合过程。
- 单会话空闲时的 4 次 CPU 样本为 2.1%、0.1%、3.1%、2.1%；四窗格加隐藏标签页持续输出时为 3.6%、4.1%、5.5%、5.8%。这是本机短时观察，不能作为性能基准；未单独统计重绘次数。

Shell 启动期间，CLI 可能在空提示符准备好前返回「终端尚未就绪」。测试中曾有两次 zsh 会话在等待 8 秒后仍返回该错误，原因未确认；随后独立 Shell 重复 5 次、隔离 GUI 连续启动 19 次均未复现，不能据此认定问题已经解决。


同日验证当前窗格搜索、标题栏标签和当时未发布版本的 8 位 ID：

- 在独立 worktree 完成实现与 review。固定 MyGo v0.7.4 已提供所需接口，未更换依赖；darwin-arm64 原生库 SHA-256 为 `6f385d3221f8c776ba40530db9baf8c71478907897959849896eeb0ddbf16b41`。
- 使用已校验原生库运行全量测试、app/control/shell 竞态检查、`go vet` 和 `make build`，均通过。fish、zsh、bash 与原生终端测试实际运行。另独立复跑短 ID 分配、标题协议、搜索生命周期、控制权和空闲计时测试。
- 隔离 GUI 使用临时 HOME、独立 zsh 和控制 socket。CLI 文本及 JSON 返回完整 8 位 ID，拒绝前缀和已退出会话的 ID；同一临时 HOME 再次启动后继续分配，未复用旧 ID。
- 真实窗口验证单标题、双标签等宽、搜索计数与高亮、搜索框中的位置切换及分屏快捷键。搜索期间 Agent 命令继续执行，中文和 emoji 输出完整；实际全屏窗口变为 1920 × 1080 DIP，标签重新均分宽度。主会话已回读对应内容截图。
- macOS 辅助功能接口确认测试窗口三个系统按钮均为 16 × 16 DIP，最右按钮与标签区之间有 7 DIP 间隔；两个标签各宽 337.5 DIP。窗口内容截图不含系统按钮，系统单窗口截图接口返回 `could not create image from window`，按钮占位以实际坐标核验。
- UI 与原生终端测试覆盖中文和 emoji 搜索、自动换行、resize、替代屏幕、持续输出、历史淘汰、搜索词隔离、空查询、切换和关闭后的回调，以及搜索不改变控制权和空闲计时。远端标题使用本地模拟协议验证，未连接真实 SSH。
- 本次自动化输入不能代替物理键盘、系统剪贴板或系统输入法组合过程的验收。

分屏补验确认仅当前窗格显示搜索框，输入中文搜索词后两个会话的 `session read` 均不含该词；点击当前窗格的接管按钮后进入 `human_takeover`。关闭目标窗格和另一标签后恢复单标题，最后关闭测试窗口并确认测试 Shell 退出。点击标签不改变窗口坐标。

此前两种自动化拖动事件均未移动窗口，不能据此确认实际鼠标行为。用户随后人工实测并确认，单标题和空白区拖动、多标签空白区拖动、标签点击不移动窗口，以及退出全屏后拖动均有效。另在隔离 zsh 启动画面观察到单个 `s` 回显，初始化回显过滤函数与 master 相同，但尚未通过基线运行确认来源，未将其归因为本次改动。


同日调整会话和标签 ID 格式后，使用临时状态目录验证两个序列分别从 `session_01`、`tab_01` 开始，并覆盖 09 至 10、99 至 100、分屏、并发、重启、损坏、耗尽及写入失败。旧 `id-high-water` 文件在测试中保持原样。

使用真实 CLI 连接临时模拟 socket，核对文本、JSON、创建响应和完整新旧 ID 的原样传递；旧 CLI 请求使用既有 v2 协议模拟。未重新启动 GUI。全量测试、app/control/shell 竞态检查、`go vet`、`make build` 和 OpenSpec 严格校验均通过；fish、zsh、bash 及原生终端测试未跳过。


2026-11-12 验证远端失效恢复和自动接入设置：

- 从本 worktree 编译 GUI 和 CLI，使用临时 HOME、独立 socket 和嵌套 Bash。没有运行安装版 App 或操作现有 SSH 会话。
- 隔离 GUI 验证默认关闭、设置窗口、首次自动接入、内层 Bash 退出后的同窗格恢复、重启保留开关，以及关闭后恢复确认框。
- 主会话在开发完成后统一 review，开发代理修复旧请求取消影响新接入、原有 EXIT trap 参数被改变及已完成请求被误报未知的问题。相关回归先复现失败，再验证通过。
- 校验过的 MyGo v0.7.4 原生库支持全量测试实际运行，无跳过。review 修复后完成受影响包测试和 race；最终诊断调整运行定向测试和 race。主会话独立执行最终构建、vet 和关键回归抽查，均通过。
- 后续 Shell 协议修复通过隔离 Bash 测试验证，未重复 GUI 全流程。未验证真实 SSH、物理键盘或系统输入法，自动化结果不代替这些验收。

2026-11-27 实现并验证受管 SSH 会话（OpenSpec `stateful-ssh-session`）：

- 远端执行组件 `internal/shell/managed_component.py` 为 Bash 分配真实控制终端（`pty.fork`），FD 0/1/2 接同一 slave，另用 FD 3 收命令、FD 4 发结构化状态；`set -m` 启用作业控制。命令在原 Bash 顶层 `eval`，`cd`/`export`/`source` 状态跨请求保留。登录 Shell 初始化可能混入 stdout，组件先打随机同步标记，后端从标记后解析长度前缀帧。
- 最小验证探针 `scripts/managed-probe/`（本地 PTY 与隔离 sshd 两条路径）覆盖：超时分支自检、状态延续、提示符与伪造通知、前台 stdin、Ctrl+C 保留 Bash 与目录、SIGWINCH、子 Shell 前台、Bash 自身退出、人工接管/交还及未提交输入保留。所有等待用单调时钟截止时间，清理时继续消费 PTY 输出、关写端、`waitpid(WNOHANG)` 收尸，超时只终止本用例进程组。bash 3.2 的 `read -t` 超时返回 1（4+ 返回 >128），人工模式据此轮询，规范模式下未提交输入留在内核行缓冲不丢失。
- 后端 `internal/shell/managed.go` 等集中处理执行准入、输入归属、交还、空闲 60 秒计时和按请求 ID 关联完成通知；CLI 超时/断线只结束等待并报告结果未知，远端明确退出码（含 255）原样返回。`sshlink.OpenChannel` 复用专属 master，连接不可用或启动失败不回退直连。`ssh open` 经能力协商创建受管标签页，旧窗口拒绝。
- 隔离验收 `scripts/test-ssh-managed.py`（`-tags e2e` GUI+CLI、临时 sshd、独立控制 socket、仅激活本测试窗口）通过：connect/open、状态延续、实时输出与目录标题、CLI 超时未知、接管 Ctrl+C 退出码 130、交还保留目录、vim 接管编辑退出交还、同目标独立且复用同一 master、分屏不换会话、disconnect 后报告失效并拒绝新命令。
- 全量 `go test -count=1 ./...`、`make build`、`go vet`、OpenSpec 严格校验通过；设置校验过的上游原生库后 `internal/app`、`internal/control`、`internal/shell` 竞态检查通过，原生终端测试实际运行。
- 限制：自动化树不暴露标签右键原生菜单，未能在 GUI 自动化中点击「关闭标签页/关闭当前窗格」，关闭只释放对应会话由后端单元/工作区测试覆盖；窗口尺寸变化经组件级 SIGWINCH 验证，未做 GUI 拖动 resize。既有 `scripts/test-ssh-local.py` 在本机因登录 Shell 初始化向 stdout 打印文本而断言失败，属环境噪声，`ssh run` 转发与退出码本身正常；受管路径用同步标记规避。自动化输入不代替物理键盘、系统剪贴板或真实远端服务器验收。

同日修复主会话独立复现的四个审查问题（仅无窗口测试与隔离 sshd/PTY，未启动真实桌面窗口）：

- 迟到 DONE 匹配已放弃请求后同样恢复 Agent 就绪与空闲计时；人工接管时交回输入归属。回归从 Agent 空闲起步，避免初始 READY 遮蔽。
- 人工空提示符的空回车也发 HDONE 消费通知，pending 不再永久挂起；非空输入的提交保护不变。
- 粘贴改为远端完整写入回执（POK/PFAIL）后才报告成功；组件用非阻塞写循环处理短写与 EAGAIN。发送前取消明确未发送且不补发，已开始写入但断线/无法确认报告 `ErrPasteUnknown`；接管与关闭按是否已出队区分未发送/未知。
- Close 丢弃队列中未发送的请求并明确报告未执行，已出队写入的请求报告未知；取消未发送请求同时清理输出文件。finish/finishPaste 幂等，迟到回执不改变其他请求。
- 每项均先临时回退修复确认回归测试失败，再恢复验证通过。新增探针用例 human_empty_enter 与 paste_full_write（200KB 原始模式读取，验证短写循环与数据完整），本地 PTY 与隔离 sshd 各 11 项全部通过。
- `GOWORK=off go test -count=1 -timeout=150s ./...`、设置校验过原生库后的 app/control/shell 竞态检查、`make build`、`go vet`、OpenSpec 严格校验均通过。本轮未做真实桌面 GUI 验收；既有 GUI 记录为修复前版本，不能替代修复后的桌面测试。
