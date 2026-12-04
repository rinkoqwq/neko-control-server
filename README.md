# Neko Control

基于Web的业余无线电电台远程控制

![ui](./assets/ui.png)

## 功能特性

- **Web操控**: 只需在浏览器上打开网页，就能随时随地操作你的远程电台
- **兼容性高**: 通过 Hamlib控制业余无线电台，支持Icom、Yaesu、Kenwood、Xiegu等不同品牌电台
- **功能丰富**: 可控制频率、模式、频率、功率等各项参数，支持自定义串口指令
- **音频流**: 支持 WebRTC 和 WebSocket 两种音频传输方式，内置音频均衡器配置管理，实现远程监听和发射
- **rigctld 兼容**: 内置 rigctld 兼容 TCP 服务器，可供第三方日志/控制软件使用
- **Cloudlog 集成**: 自动同步频率和模式信息到 Cloudlog/Wavelog 日志平台
- **多电台配置**: SQLite 存储多个电台配置文件，支持热切换
- **跨平台**: 支持 Linux (amd64/arm64)、macOS (amd64/arm64)、Windows (amd64)

## 运行

### 启动

```bash
./neko-control
```

服务器默认监听 `:8080`，并同时在 `:8443` 提供 HTTPS。本机打开 `http://127.0.0.1:8080`。其他设备打开启动日志里的 `https://<本机IP>:8443`；浏览器会提示连接不安全，点“高级”后继续即可使用麦克风。

没有证书时会在 `./data/tls` 自动生成一张自签证书，之后一直沿用。要换成自己的证书，在设置的 Remote access 里导入 `cert.pem` 和 `key.pem`。不需要 HTTPS 时加 `-tls-listen ""`。前端静态文件从 `./frontend` 目录加载。

### 命令行参数

| 参数            | 默认值                          | 说明                                         |
| --------------- | ------------------------------- | -------------------------------------------- |
| `-listen`       | `:8080`                         | HTTP 监听地址                                |
| `-tls-listen`   | `:8443`                         | HTTPS 监听地址（留空则关闭）                 |
| `-tls-dir`      | `./data/tls`                    | 证书目录（`cert.pem` 与 `key.pem`）          |
| `-quick-poll`   | `1000`                          | 快速轮询间隔 (ms)，用于频率、PTT、信号表     |
| `-slow-poll`    | `5000`                          | 慢速轮询间隔 (ms)，用于模式、VFO、功能、电平 |
| `-debug`        | `0`                             | Hamlib 调试级别 (0-5)                        |
| `-static`       | `./frontend`                    | 前端静态文件目录                             |
| `-db`           | `neko.db`                       | SQLite 数据库路径                            |
| `-stun`         | `stun:stun.cloudflare.com:3478` | STUN 服务器 URL                              |
| `-turn-url`     | (空)                            | TURN 服务器 URL                              |
| `-turn-user`    | (空)                            | TURN 用户名                                  |
| `-turn-pass`    | (空)                            | TURN 密码                                    |
| `-rigctld`      | `:4532`                         | rigctld TCP 监听地址 (留空禁用)              |
| `-list-devices` | `false`                         | 列出可用音频设备后退出                       |
| `-model`        | `0`                             | Hamlib 电台型号 ID (无配置文件时的后备)      |
| `-port`         | (空)                            | 串口路径 (无配置文件时的后备)                |
| `-capture`      | `-1`                            | 录音设备索引 (无配置文件时的后备)            |
| `-playback`     | `-1`                            | 放音设备索引 (无配置文件时的后备)            |

### 使用示例

```bash
# 查看可用音频设备
./neko-control -list-devices

# 指定监听端口并启用 Hamlib 调试
./neko-control -listen :9090 -debug 2

# 不使用配置文件，直接指定电台参数启动
./neko-control -model 3085 -port /dev/ttyUSB0 -capture 0 -playback 1

# 使用自定义数据库路径
./neko-control -db /path/to/my-station.db
```



## 系统依赖

编译本项目需要以下系统库：

### Linux (Debian/Ubuntu)

```bash
sudo apt-get install build-essential libasound2-dev libudev-dev libopus-dev libopusfile-dev
```

还需要安装 Hamlib：

```bash
# 从源码编译 Hamlib (推荐 4.7.1+)
curl -L https://github.com/Hamlib/Hamlib/releases/download/4.7.1/hamlib-4.7.1.tar.gz | tar xz
cd hamlib-4.7.1
./configure --prefix=/usr/local --disable-shared --enable-static --without-readline
make -j$(nproc)
sudo make install
sudo ldconfig
```

### macOS

```bash
brew install automake libtool opus opusfile

# 编译 Hamlib
curl -L https://github.com/Hamlib/Hamlib/releases/download/4.7.1/hamlib-4.7.1.tar.gz | tar xz
cd hamlib-4.7.1
./configure --prefix=/usr/local --disable-shared --enable-static --without-readline --without-libusb
make -j$(sysctl -n hw.ncpu)
sudo make install
```

### Windows (MSYS2 UCRT64)

```bash
pacman -S mingw-w64-ucrt-x86_64-go mingw-w64-ucrt-x86_64-gcc \
  mingw-w64-ucrt-x86_64-pkg-config mingw-w64-ucrt-x86_64-opus \
  mingw-w64-ucrt-x86_64-opusfile mingw-w64-ucrt-x86_64-libogg \
  make autoconf automake libtool

# 编译 Hamlib
curl -L https://github.com/Hamlib/Hamlib/releases/download/4.7.1/hamlib-4.7.1.tar.gz | tar xz
cd hamlib-4.7.1
./configure --prefix=/ucrt64 --disable-shared --enable-static --without-readline
make -j$(nproc)
make install
```

## 编译

```bash
cd server

# 确保 CGO 已启用
export CGO_ENABLED=1

# 编译服务器
go build -o neko-control ./cmd/server/
```

