# clipstack 设计文档

面向贡献者的实现说明：技术选型、架构、关键设计决策与已踩过的坑。界面外观见 [README 截图](README.md#截图)。

## 1. 目标与取舍

一个常驻后台的剪贴板历史工具，要求：

- **空闲零成本**：没有剪贴板变化、面板不显示时，CPU 占用为 0（不轮询）；
- **唤起足够快**：快捷键到面板可见 < 100 ms，面板出现在鼠标附近、置顶于任意应用之上；
- **选中即粘贴**：不需要用户再回目标窗口按一次 `Ctrl+V`；
- **少依赖**：运行时只用发行版自带的 GTK3，不引入脚本运行时、数据库或守护进程框架。

为此选择「GTK3 负责 UI 与剪贴板数据面 + 裸 X11 负责控制面（抢键 / 模拟输入 / 定位）」的组合。

## 2. 技术选型

| 方案 | 结论 | 原因 |
|---|---|---|
| 纯 GTK3 | 不可行 | GTK3 没有进程外全局快捷键 API，也无法向其它程序注入按键 |
| 桌面 DBus 接口 | 不可行 | 各桌面实现不一致，只能注册"唤起命令"，做不到"按下即弹、弹完粘贴"的闭环 |
| X11（`XGrabKey` + `XTest`） | 采用 | 系统级抢键，任意焦点状态下有效；XTest 可注入 `Ctrl+V` |
| Go + cgo（gotk3 v0.6.3） | 采用 | 单二进制、goroutine 处理 X11 事件循环、cgo 代码集中在 `x11` / `fileclip/clipboard` 两个包 |
| Python / Electron | 放弃 | 常驻内存与启动开销显著高于等价的原生方案 |

代价：必须依赖 cgo 与系统 GTK3 开发头文件构建；不能跑在纯 Wayland 会话（见 §6）。

## 3. 架构

```
┌────────────────────────────────────────────────────────────────────┐
│                        clipstack 进程（常驻）                       │
│                                                                    │
│  ┌─────────────────────── GTK 主线程（主循环）──────────────────┐  │
│  │  GtkClipboard ──owner-change──▶ 捕获 ──▶ Store ──▶ 磁盘       │  │
│  │      ▲                                                        │  │
│  │      │ SetText / SetImage / set_with_data                     │  │
│  │  Panel（GTK 无边框置顶窗口）                                  │  │
│  │   ├─ ListBox：↑/↓ 移动高亮，Enter → 粘贴                      │  │
│  │   ├─ focus-out / 点击面板外 → 自动隐藏                        │  │
│  │   └─ 选中 → 写回剪贴板 → 隐藏 → 延时 → 模拟 Ctrl+V            │  │
│  └────────────────────────────────────────────────────────────┘  │
│                              ▲ glib.IdleAdd（跨线程投递）          │
│  ┌─────────────────── X11 监听 goroutine ────────────────────┐    │
│  │  独立 X Display 连接                                        │    │
│  │   ├─ XGrabKey：系统级抢键，覆盖锁定键组合变体                │    │
│  │   ├─ XPending + poll(fd)：空闲 0 CPU，无轮询                 │    │
│  │   └─ 命中 → IdleAdd → 主线程 Toggle 面板                    │    │
│  │   按需：XTestFakeKeyEvent（Ctrl+V）、XQueryPointer（定位）    │    │
│  └────────────────────────────────────────────────────────────┘    │
│  辅助：单实例 flock / SIGTERM 优雅退出 / JSON 配置                  │
└────────────────────────────────────────────────────────────────────┘
```

### 3.1 复制链路（任意应用 → clipstack）

1. 用户在应用 A 按 `Ctrl+C`，A 取得 CLIPBOARD 所有权；
2. GTK 发出 `owner-change` 信号（XFixes selection notification，**推送**而非轮询）；
3. 主线程按 **文件 → 文本 → 图片** 的顺序读取：先看 `text/uri-list` /
   `x-special/gnome-copied-files`，命中就只记引用路径，不再读文本；
4. 内容指纹（SHA-256 前 8 hex）去重 → 头插历史 → 超限淘汰（同步删除图片副本）→ 防抖写盘。

### 3.2 粘贴链路（clipstack → 应用 B）

1. 面板上 `Enter` 或单击选中第 i 条；
2. 写回系统剪贴板（clipstack 成为新 owner），同时记录「自身写入指纹 + 抑制时间窗」：
   文本用 `SetText`、图片用 `SetImage`、文件用 `gtk_clipboard_set_with_data` 提供
   `text/uri-list` + `x-special/gnome-copied-files`（+ 纯文本兜底），**只写路径引用**；
3. 隐藏面板 → 等 GTK 完成所有权声明（`paste_delay_ms`，默认 120 ms）→ 轮询 `XGetInputFocus`
   等窗口管理器把键盘焦点交还应用 B（最多 800 ms）；
4. `XTestFakeKeyEvent` 注入 `Ctrl+V`；
5. 这一次的 `owner-change` 被「抑制窗口 + 指纹匹配」拦下，避免刚粘贴的内容重复入史（防回环）。

## 4. 模块划分

```
internal/
├── config/   配置加载/默认值/原子保存（字段级校验，非法值回退默认）
├── store/    历史唯一事实源：内存切片 + JSON/PNG 持久化 + 去重淘汰（互斥锁保护）
├── fileclip/ 文件引用：file: URI ↔ 本地路径、路径规范化/存在性过滤（纯逻辑，可单测）
│   └── clipboard/  cgo：把 URI 列表写进 GTK 剪贴板、把剪贴板读成路径列表
├── x11/      CGO 封装：XGrabKey / XPending+poll / XTestFakeKeyEvent / XQueryPointer；
│             所有 Xlib 调用由互斥锁串行化，另有链式 X 错误处理器
├── ui/       面板（panel.go）、设置窗口（settings.go）、托盘菜单（traymenu.go）、
│             主题与字体 CSS（theme.go）、窗口图标（icon.go）
└── app/      策略层：捕获时机、防回环、粘贴时序、防抖保存、单实例、信号处理
```

依赖方向单向：`app → ui / store / x11 / config`，无环。职责边界：

| 模块 | 边界 |
|---|---|
| `config` | 唯一读写 `config.json` 的地方 |
| `store` | 唯一持有历史的地方；文件条目只存路径，**永不**碰磁盘文件 |
| `fileclip` | 路径/URI 的唯一转换实现；不依赖 GUI |
| `x11` | 进程内唯一的 Xlib 封装；其余代码不直接碰 C |
| `ui` | 面板生命周期与交互；选中通过 `onPaste(index)` 上抛 |
| `app` | 装配与策略；不含任何 UI 布局或 Xlib 细节 |

## 5. 关键设计决策

1. **剪贴板监听用事件而非轮询**：`owner-change` 由 X 服务器推送；X11 goroutine 用
   `XPending()` 检查队列，队列空时在「连接 fd + 唤醒管道」上 `poll(-1)`（不进 Xlib）。
   两条链路都没有定时器，这既是「空闲零开销」的根基，也避免线程成为 `event_waiter`。
2. **抢键要覆盖锁定键变体**：`XGrabKey` 只对完全匹配的修饰键状态生效，CapsLock/NumLock
   会改变状态位，每个组合都注册 `{0, Lock, Mod2, Lock+Mod2}` 等变体，否则
   「开了 NumLock 快捷键就失灵」。
3. **面板内键盘导航靠 `XGrabKeyboard`**：窗口管理器把焦点判给谁并不可靠，弹出时直接抓键盘，
   托盘唤起（无窗口焦点）时也能 `↑/↓/Enter`。
4. **Xlib 调用必须串行化，`XInitThreads()` 还要更早**：线程锁只能在还没打开任何 display
   时装上，因此 `x11.InitThreads()` 排在 `gtk.Init` 之前。但光有锁不够：同一条连接上
   「一个线程阻塞在 `XNextEvent`、另一个线程调 `XSync` 等回复」会触发 libX11 的
   `xcb_io.c:257` 断言并 SIGABRT（0.0.2 的偶发崩溃）。`x11.Conn` 用一把互斥锁包住全部 Xlib
   调用，事件循环改为 `XPending` + `poll(连接 fd)`，控制线程改完 X 状态后立刻写唤醒管道。
   详见 `internal/x11/x11.go` 顶部注释。
5. **持久化用 JSON + PNG，不引数据库**：原子写（临时文件 + rename）足够；图片以内容指纹命名，
   淘汰时同步删除，避免磁盘无限增长。
6. **主题靠窗口级 CssProvider，不改全局主题**：样式都带 `#clipstack-panel` 前缀；同一窗口只保留
   一个 provider，换肤时**原地 `LoadFromData`**，而不是「新建一个 + 摘掉旧的」。
7. **半透明只作用于背景**：窗口设置 RGBA visual，皮肤用 `rgba()` 背景 + `border-radius`
   裁剪出真圆角，文字与图标保持实心。`gtk_window_set_opacity()` 在窗口 realize 之前调用会
   静默空转，必须在 realize 之后写。
8. **内存按需回收**：面板隐藏后销毁行树，并在空闲回调里跑一次 GC + `malloc_trim(0)`，
   把面板态涨上去的内存交回内核（否则 glibc arena 会一直留着）。实测常态内存 15–20 MB。

### 5.1 GTK3 / cgo 实现要点

改动相关代码前值得先看一眼的坑：

- **CSS 继承打不过主题**：桌面主题常给 `label` / `*` 直接写字体与颜色，直接命中的规则永远赢过
  继承值。字号/字体/字色必须落到具体 class（如 `.crow-preview`）上。
- **GTK3 的 `font-family` 只接受单个族名**，逗号分隔的备选列表会被判语法错误；缺字回退交给
  Pango/fontconfig。
- **子控件不会被父级 `border-radius` 裁剪**：行背景一旦贴边就会从窗口圆角处「露头」，滚动区
  必须内缩（`内缩 ≥ 半径 × 0.29`）。
- **滚动条有主题自带的分隔线**：`scrollbar.right { border-left }` 在浅色面板上就是一条黑竖线，
  必须显式 `border: none`。
- **gotk3 的 finalizer 跑在独立 goroutine**：在那里 `g_object_unref` 不安全，可导致 SIGSEGV。
  已把 `glib.FinalizerStrategy` 改为投递回主循环；显式 `Unref` 的对象必须先
  `runtime.SetFinalizer(obj, nil)`，否则会二次释放。
- **gotk3 v0.6.3 的 `SelectionData.GetData()` 是坏的**：调用即 SIGSEGV。读任意 selection 目标
  都得自己 cgo 一层 `gtk_clipboard_wait_for_contents` + 拷贝字节。
- **文件管理器复制文件时同时给文本**（`text/plain` 里是路径列表）：先读文本就会把文件记成
  文本记录，粘贴时只剩路径字符串。必须**先问 URI、再问文本**。
- **`x-special/gnome-copied-files` 不能省**：只有标准 `text/uri-list` 时，Nautilus/Nemo/Caja
  不认为剪贴板里是「可复制的文件」。
- **切片的「假清空」**：`s = s[:0]` 只是改长度，底层数组仍持有控件指针；销毁后必须逐个置 `nil`。
- **libX11 1.8.x 的 `poll_for_event()` 硬断言**：一条 Display 上不能同时有线程阻塞等事件、
  另一个线程等回复，否则直接 abort（见 §5 第 4 条）。唤醒管道**读写两端都要 `O_NONBLOCK`**：
  只设写端时，排空管道的第二次 `read()` 会永久卡死事件循环。
- **GDK 默认 X 错误处理器遇到 BadWindow 会 `exit(1)`**：遍历窗口树时窗口被销毁很常见，
  必须装链式处理器，只吞掉 BadWindow / BadMatch / BadDrawable。
- **读 selection 会跑嵌套 GTK 主循环**：`owner-change` 可能在读取期间再次触发捕获，需要
  重入保护；`g_malloc` 的返回值要用 `g_free` 释放，不要混用 C `free`。
- **SNI watcher 上线晚于自启进程**：实测自启 09:22:02.5、Cinnamon 的 `xapp-status`
  applet 09:22:02.83 才加载，此时 `RegisterStatusNotifierItem` 报
  "name ... was not provided by any .service files"；只试一次会整场会话没有托盘图标。
  必须订阅 DBus `NameOwnerChanged`，在 watcher 上线/崩溃重启时重新注册（事件驱动），
  并留一个低频兜底；watcher 换实例后旧连接要先 `Close()` 再重建。
- **任意 goroutine 的 panic 都会终止进程**：X11 事件循环、托盘事件分发等长期
  goroutine 统一经 `safeGo` 启动并兜住 `recover()`，把单点异常降级为日志。

## 6. 数据结构

```go
// 一条历史（JSON 兼容字段）
type Entry struct {
    ID    string   `json:"id"`              // 随机 12 hex
    Kind  Kind     `json:"kind"`            // text | image | file
    Text  string   `json:"text,omitempty"`  // 文本内容（内嵌）
    Image string   `json:"image,omitempty"` // 文件名，相对 images/
    Files []string `json:"files,omitempty"` // 文件条目的引用路径（本地绝对路径）
    W, H  int      `json:"w,omitempty"`     // 图片原始尺寸
    Hash  string   `json:"hash,omitempty"`  // 内容指纹（sha256 前 8 hex）
    Bytes int      `json:"bytes,omitempty"`
    Ts    int64    `json:"ts"`              // Unix 秒
}
```

三种条目对磁盘的所有权完全不同：文本内嵌在 `history.json`；图片是**本程序生成的副本**
（淘汰/清空时删除）；文件条目只有路径，**磁盘上的文件归用户所有**，删除记录、清空历史、
收缩上限都不会对它们做任何写操作。

去重规则：与最新条目指纹相同则忽略；与历史中某条相同则删除旧条目并置顶。

## 7. 已知局限

1. **仅支持 X11**：纯 Wayland 下 `XGrabKey` / `XTest` 不可用，程序启动时检测并明确报错。
2. **粘贴假设 `Ctrl+V`**：极少数应用（如 Emacs 默认键位）不响应。
3. **不区分敏感内容**：密码管理器复制的密码同样入史（与同类工具一致），缓解手段是数据目录 0700。
4. **快捷键可能被占用**：抢键失败时给出提示并继续运行，由用户换键，程序不会自动降级。
5. **文件粘贴依赖目标程序**：只提供引用（`text/uri-list` 等）。支持文件的目标能拿到真实文件；
   只能收文本的控件（普通文本框、终端）只会得到路径——与文件管理器行为一致。
6. **文件条目需要原文件仍可访问**：路径失效（删除、分区未挂载）时不粘贴，面板标注「已不存在」；
   记录本身保留，卷重新挂载后即可再次使用。
7. **常驻内存以 GTK 为地板**：实测常态 15–20 MB（PSS，随历史条目数量与面板使用小幅波动），
   其中大部分来自 GTK 组件与自有二进制代码页，可压缩空间有限。
