# clipstack

轻量高效，简约现代——专为 Linux 桌面打造的剪贴板历史管理器：按 `Super+V` 在鼠标位置弹出历史面板，选中即自动粘贴。
Go + GTK3 单文件实现，空闲 CPU 为 0，常态内存 15–20 MB。

## 特性

- 文本与图片历史（图片自动落盘为 PNG），按内容指纹去重
- 文件条目：只记录引用路径，粘贴时以 `text/uri-list` 交给目标程序（不复制、不移动、不删除原文件）
- 全局快捷键唤起，跟随鼠标弹出，失焦或点击面板外自动隐藏
- `↑/↓` 选择、`Enter` 粘贴；滚轮浏览，单击条目直接粘贴
- 主题（浅色 / 深色 / 跟随系统）、背景半透明、字体与字号可调
- 托盘图标与右键菜单（设置 / 重启 / 清除 / 退出）

## 截图

历史面板：跟随鼠标弹出，`↑/↓` 选择、`Enter` 或单击粘贴，文件条目也按路径还原为真实文件。

![历史面板](docs/screenshots/history.png)

设置窗口：不透明度、主题、字体与字号、全局快捷键、历史上限，保存即生效。

![设置窗口](docs/screenshots/settings.png)

托盘：悬停显示历史条数与当前快捷键，左键唤出面板，右键打开菜单。

![托盘](docs/screenshots/tray.png)

## 环境要求

- Linux Mint 20+、Ubuntu 20.04+ 或同类发行版
- **X11 会话**（全局抢键与模拟粘贴依赖 X11，纯 Wayland 不支持）
- 运行时依赖：GTK3（桌面环境自带）

## 安装

```bash
# deb（推荐，自动装桌面菜单与图标）
sudo apt install ./clipstack_0.0.2_amd64.deb

# AppImage（免安装）
chmod +x clipstack-0.0.2-x86_64.AppImage && ./clipstack-0.0.2-x86_64.AppImage
```

各版本的发行说明、附件对比与 SHA-256 校验值见 [docs/releases/](docs/releases/)。

### 从源码构建

```bash
sudo apt install golang gcc pkg-config libgtk-3-dev libglib2.0-dev libx11-dev libxtst-dev

git clone https://github.com/<owner>/clipstack.git && cd clipstack
./build.sh            # 产出 bin/clipstack
./package.sh          # 可选：生成 dist/ 下的 deb 与 AppImage
```

构建机没有 root 权限时，可把开发包装进用户态 sysroot（`~/gtkdev/root`）并设置
`PKG_CONFIG_SYSROOT_DIR` / `PKG_CONFIG_PATH`，`build.sh` 会自动识别。

### 开机自启

```bash
# systemd 用户服务
mkdir -p ~/.config/systemd/user
cp dist/clipstack.service ~/.config/systemd/user/
systemctl --user daemon-reload && systemctl --user enable --now clipstack

# 或桌面自启动
cp dist/clipstack.desktop ~/.config/autostart/
```

> 升级或重装前先 `pkill -x clipstack`：旧进程会继续占用托盘图标与快捷键。

## 使用

| 操作 | 行为 |
|---|---|
| `Super+V`（默认） | 唤起 / 隐藏面板，可在设置里改 |
| `↑` / `↓` | 移动高亮 |
| `Enter` 或单击条目 | 粘贴选中条目到当前光标处 |
| 滚轮 | 浏览长列表 |
| `Escape` 或点击面板外 | 关闭面板 |

托盘图标：左键唤出面板，右键菜单为 设置 / 重启 / 清除 / 退出。

## 配置

配置文件：`~/.config/clipstack/config.json`（设置窗口里的项保存即生效，其余改完重启生效）。

| 字段 | 默认 | 说明 |
|---|---|---|
| `max_entries` | `200` | 历史条目上限，超出淘汰最旧条目 |
| `theme` | `"auto"` | `light` / `dark` / `auto`（跟随 GTK 主题明暗） |
| `hotkey` | `"Super+v"` | 全局快捷键，如 `Super+v`、`Ctrl+Alt+V` |
| `panel_opacity` | `100` | 背景不透明度 40–100（文字始终实心） |
| `panel_font_family` | `""` | 面板字体族，空串表示跟随系统 |
| `panel_font_size` | `14` | 面板正文字号（px，11–20） |
| `panel_width` | `480` | 面板宽度（px） |
| `panel_max_height` | `420` | 面板最大高度，超出内部滚动 |
| `paste_delay_ms` | `120` | 面板隐藏到模拟 `Ctrl+V` 的延迟 |

数据目录：`~/.local/share/clipstack/`（`history.json` + `images/*.png`，权限 0700）。
文件条目只在这里存路径，文件本身始终留在原位置。

## 常见问题

**按 `Super+V` 先弹出开始菜单？**
Cinnamon 把单击 `Super` 绑给了主菜单。到「系统设置 → 键盘 → 快捷键」取消该绑定，
或换成 `Ctrl+Alt+V` 之类不含 Super 的组合。

**复制文件后粘出来是路径文本？**
文件条目同时提供 `text/uri-list`、`x-special/gnome-copied-files` 和纯文本兜底。
浏览器、文件管理器、LibreOffice 等支持文件的目标拿到的是**文件本身**；普通文本框、
终端这类只能收文本的控件仍会得到路径——这是桌面环境的既有约定，不是程序把文件当成了文本。

**提示「绑定失败：… 已被占用」？**
该组合被别的程序抢注了，换个组合即可。程序不会自动改用备选键。

**粘贴没反应？**
少数应用不用 `Ctrl+V`（如 Emacs 默认键位）；网络应用可尝试增大 `paste_delay_ms`。

**Wayland 下能用吗？**
不能。全局抢键与模拟输入是 X11 特性，纯 Wayland 会话下程序会直接报错退出。

## 项目结构

```
clipstack/
├── main.go              入口（参数与环境检查）
├── internal/
│   ├── config/          配置读写与桌面适配
│   ├── store/           历史记录：去重、淘汰、原子持久化
│   ├── fileclip/        文件引用路径与剪贴板读写
│   ├── x11/             XGrabKey / XTest / 快捷键解析（cgo）
│   ├── ui/              面板、设置窗口、托盘菜单、主题 CSS
│   └── app/             装配：捕获、粘贴时序、单实例、信号处理
├── docs/
│   ├── screenshots/     README 中的界面截图
│   └── releases/        各版本发行说明与附件校验值
├── dist/                systemd 服务与桌面自启动模板
├── assets/              图标等资源
├── build.sh             构建脚本
└── package.sh           deb / AppImage 打包脚本
```

架构与实现细节见 [DESIGN.md](DESIGN.md)。

## 许可证

MIT，见 [LICENSE](LICENSE)。
