<div align="center">

<br />

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg" />
  <source media="(prefers-color-scheme: light)" srcset="docs/assets/logo-light.svg" />
  <img alt="cndbgo — One Binary · Four Engines · Zero Friction" src="docs/assets/logo-dark.svg" width="420" />
</picture>

<br />

### 一行命令，驭繁为简。

**面向 Linux 裸机与虚拟机的国产数据库零依赖一键部署、自动调优与全生命周期管理工具**

<br />

<p>
  <a href="https://cndbgo.cn"><img src="https://img.shields.io/badge/version-v0.2.0-0f172a?style=flat-square&labelColor=1e293b" alt="Version v0.2.0" /></a>
  <a href="go.mod"><img src="https://img.shields.io/badge/Go-1.26+-0d9468?style=flat-square&labelColor=0f172a" alt="Go 1.26+" /></a>
  <img src="https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-0f172a?style=flat-square&labelColor=1e293b" alt="Linux amd64 | arm64" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-AGPL--3.0-0d9468?style=flat-square&labelColor=0f172a" alt="GNU AGPL-3.0" /></a>
  <a href="https://github.com/wublabdubdub/cndbgo"><img src="https://img.shields.io/badge/GitHub-wublabdubdub%2Fcndbgo-0f172a?style=flat-square&labelColor=1e293b" alt="GitHub Repository" /></a>
  <a href="https://cndbgo.cn"><img src="https://img.shields.io/badge/website-cndbgo.cn-0d9468?style=flat-square&labelColor=0f172a" alt="cndbgo.cn" /></a>
</p>

<p>
  <a href="#快速开始">快速开始</a>
  &nbsp;·&nbsp;
  <a href="#核心特性">核心特性</a>
  &nbsp;·&nbsp;
  <a href="#支持矩阵">支持矩阵</a>
  &nbsp;·&nbsp;
  <a href="#自适应调优与系统基线">自动调优</a>
  &nbsp;·&nbsp;
  <a href="#全生命周期管理">生命周期</a>
  &nbsp;·&nbsp;
  <a href="#离线部署与内置内网仓库">离线部署</a>
  &nbsp;·&nbsp;
  <a href="#自建分发站">自建分发站</a>
  &nbsp;·&nbsp;
  <a href="#许可协议">许可协议</a>
</p>

</div>

---

## 简介

**cndbgo** 采用纯 Go 构建为无外部依赖的静态单二进制，为 Linux 裸机与虚拟机提供 **达梦 DM8**、**电科金仓 KingbaseES**、**海量 Vastbase G100** 与 **瀚高 HighGo DB** 四大国产关系型数据库的一站式单机部署、硬件自适应参数调优、实例运维与 License 管理。

生产环境直接运行厂商原生二进制并自动补齐系统基线与运行库；macOS 环境支持通过 `--root` 进行无特权隔离模拟测试。

---

## 核心特性

| 能力维度 | 工程设计 |
| :--- | :--- |
| **零依赖单二进制** | 纯 Go 静态编译，无 Python/Ansible/容器运行时依赖；内置 ISO 9660（Rock Ridge / Joliet）、TAR、ZIP、RPM（CPIO）与 DEB（ar）全格式解包器，完整支持 gzip / bzip2 / XZ / [Zstandard](https://www.rfc-editor.org/rfc/rfc8878.html) 及安全路径校验。 |
| **智能介质与 ABI 匹配** | 自动探测 CPU 架构、发行版族、glibc 与 OpenSSL ABI，优先匹配已发布精简包或专用介质；24 路 HTTP/1.1 独立连接分片并发拉取并强制校验 SHA256；支持离线包打包/校验（`bundle`）、离线系统依赖（`os-pkgs/`）与纯 Go 内置局域网仓库（`serve`）。 |
| **独占 / 共存自适应调优** | 单库安装默认启用 `dedicated` 独占档充分释放硬件性能；多库安装自动切换 `coexist` 共存档，按宿主机内存 75% 均分预算并结合 SSD/HDD 介质探测动态生成参数与 Linux 内核基线。 |
| **最小权限与安全隔离** | 只读查询（`list` / `status` / `doctor` / `--dry-run`）零提权直出；写操作自动通过 `sudo` 仅透传白名单环境变量；无 `sudo` 场景可通过 `--root ~/cndbgo` 进入用户态隔离模式。 |
| **开箱即用的运维体验** | 统一注册 systemd 服务（或独立进程守护）、`/usr/local/bin` 客户端免密启动器与 `0600` 凭据文件；实时渲染 6 阶段安装进度、耗时与脱敏日志摘要；支持一键重置与无残留彻底卸载。 |
| **深度系统兼容补齐** | 自动适配 Debian/Ubuntu 64 位 [`libaio.so.1t64`](https://bugs.debian.org/cgi-bin/bugreport.cgi?bug=1062218) 符号链接、OpenSSL `EVP_KDF_` 兼容垫片（内嵌 ARM64 兼容库及 C 源码）与远端加密密码认证策略。 |

---

## 快速开始

### 一键引导安装

在具备 `root` 或 `sudo` 权限的 Linux 终端中执行以下命令。引导脚本会自动下载与当前 CPU 架构匹配的静态二进制、校验 SHA256 并链接至 `/usr/local/bin/cndbgo`（优先使用 `curl`，回退至 `wget`，缺失时自动通过系统源补齐 `curl` 与 CA 证书）：

```sh
# 方式一：仅安装 CLI 工具（推荐先查看本机介质匹配情况再按需安装）
curl -fsSL https://cndbgo.cn/get | bash -s cli
cndbgo list
cndbgo install dm8

# 方式二：一键安装指定数据库（单库或多库）
curl -fsSL https://cndbgo.cn/get | bash -s dm8
curl -fsSL https://cndbgo.cn/get | bash -s dm8 kingbase

# 方式三：按共存档一键部署全部四库（安装瀚高企业版前请先放置官方 License）
curl -fsSL https://cndbgo.cn/get | bash
```

> **提示**
> - 使用 `wget` 可执行 `wget -qO- https://cndbgo.cn/get | bash`（要求分发包与校验文件使用直链）；无下载器环境可将 [server/www/get](server/www/get) 随镜像拷贝至主机后执行 `bash ./get`。
> - 引导安装会将分发源记录在 `/opt/cndbgo/.state/mirror`；CLI 依次按 `--mirror` → 环境变量 `CNDBGO_MIRROR` → 已保存分发源 → `https://cndbgo.cn` 解析镜像地址。

### 进阶安装示例

```sh
# 指定大版本（-v / --version）与兼容模式（-m / --mode）
cndbgo install kingbase -v8 -m mysql
cndbgo install vastbase --version=2.2 --mode pg
cndbgo install highgo -v4.5                       # 安装自带 7 天试用的 V4.5 安全版

# 指定自定义数据目录（-d / --data-dir），支持自动按盘探测 SSD/HDD 与前置空间核验
cndbgo install kingbase -d /mnt/nvme/kb           # 单库直接使用该目录
cndbgo install dm8 kingbase -d /mnt/nvme/dbs      # 多库自动拆分为 dm8/ 与 kingbase/ 子目录

# 纯离线目录安装与批量授权注入
sudo cndbgo install all --local-dir ./media --license-dir ./licenses

# 无 sudo 权限的用户态隔离模式
cndbgo --root ~/cndbgo doctor
```

---

## 支持矩阵

### 数据库引擎总览

| 数据库 | 引擎标识 | 大版本（**默认**） | 默认模式 | 支持兼容模式 | 系统账号 | 默认数据目录 | 默认端口 | 客户端 |
| :--- | :--- | :--- | :--- | :--- | :--- | :--- | ---: | :--- |
| **达梦 DM8** | `dm8` | **DM8** | `oracle` | `oracle` / `mysql` / `pg` / `sqlserver` / `native` | `cndbgo-dm` | `/data/cndbgo/dm8` | `5236` | `disql` |
| **电科金仓 KingbaseES** | `kingbase` | **V9**、V8 | `oracle` | `oracle` / `mysql` / `pg` / `sqlserver` | `cndbgo-kb` | `/data/cndbgo/kingbase` | `54321` | `ksql` |
| **海量 Vastbase G100** | `vastbase` | **V3.0**、V2.2 | `oracle` | `oracle` / `mysql` / `pg` / `sqlserver` | `cndbgovb` | `/data/cndbgo/vastbase` | `54322` | `vsql` |
| **瀚高 HighGo DB** | `highgo` | **V9.0** 企业版、V4.5 安全版 | `pg` | `pg` | `cndbgo-hg` | `/data/cndbgo/highgo` | `5866` | `psql` |

- 所有程序默认安装于 `/opt/cndbgo/<引擎标识>`，初始凭据以 `0600` 权限保存在 `/opt/cndbgo/.state/<引擎标识>.credentials`。
- `-v` / `--version` 忽略大小写与前导 `v`（安装指定 `-v` 时限单库）；`-m` / `--mode` 忽略大小写（多库显式指定时须均支持该模式）。
- 金仓 V9 Oracle 模式优先采用官方 V9R2 精简包（约 251–265 MiB，Debian/Ubuntu 优先 DEB，其他 Linux 优先 RPM），其余模式按架构自动匹配 V9R3 / V9R4 / V9R1 全模式 ISO；V8R6 单 ISO 覆盖全模式。

### 操作系统与 CPU 架构

| Linux 发行版 | `x86_64` (`amd64`) | `aarch64` (`arm64`) |
| :--- | :--- | :--- |
| **银河麒麟 V10** | 四库完整匹配 | 四库完整匹配 |
| **openEuler 22.03 / 24.03** | 四库完整匹配 | 四库完整匹配（24.03 支持专用 DM8 ISO） |
| **Rocky Linux 9 / CentOS 7** | 四库完整匹配 | 四库完整匹配 |
| **Ubuntu 22.04** | 四库完整匹配 | 四库完整匹配 |
| **其他 Linux / `loongarch64` / `sw64`** | 同一套 CLI，可通过自定义 `manifest.json` 扩展发行版、架构与 ABI 规则 | 同左 |

> 清单默认登记 24 个介质槽位。参考文档：[达梦环境要求](https://eco.dameng.com/document/dm/zh-cn/faq/faq-dm-product) · [金仓安装手册](https://help.kingbase.com.cn/v8/install-updata/install-linux/install-linux-3.html) · [海量安装手册](https://docs.vastdata.com.cn/zh_CN/VastbaseG100/V3.0.8/1/092436a0aebd419b82ed163f9d3148d4) · [瀚高安装手册](https://highgo.com/document/zh-cn/develop/install.html)

---

## 本地免密登录与连接安全

生产安装会将 `/usr/local/bin/{disql,ksql,vsql,psql}` 链接至 `/opt/cndbgo/bin` 下的客户端启动器（若宿主机已有同名命令则予以保留并输出完整路径）。请以 `root` 或通过 `sudo` 执行（启动器不为普通用户自动提权，避免越权访问）：

| 数据库 | 本机登录命令 | 本机认证机制 | 远端 TCP / JDBC 默认认证 |
| :--- | :--- | :--- | :--- |
| **达梦 DM8** | `disql` 或 `disql / as sysdba` | 启动器补充 `dmdba` 附加组，[OS 认证](https://eco.dameng.com/document/dm/zh-cn/faq/faq-db-changes.html)以 `SYSDBA` 登录 | 口令认证 |
| **电科金仓** | `ksql` | 以 `system` 经回环 TCP 连接 `test`（本机 `trust`） | `scram-sha-256` |
| **海量 Vastbase** | `vsql -r` 或 `vsql` | 以 `cndbgovb` 经实例 Unix Socket 连接 `vastbase`（本机 `trust`） | `sha256`（使用 `vbadmin` 账号） |
| **瀚高 V9.0 企业版** | `psql` | 以 `highgo` 经回环 TCP 连接 `highgo`（本机 `trust`） | `scram-sha-256` |
| **瀚高 V4.5 安全版** | `psql` | 以 `sysdba` 经回环 TCP 连接 `highgo`，读取 `/root/.pgpass` | `sm3` |

- 远端连接**一律禁用 `trust`**，仅放行强口令加密认证；如需收紧来源网段，可编辑对应实例数据目录下的 `sys_hba.conf` 或 `pg_hba.conf`。
- 自定义初始口令可通过 `--password` 指定（12–47 位，须同时包含大小写字母、数字与 `_@#%+=,-` 中的符号）。
- 卸载达梦时自动撤销 `dmdba` 成员关系；卸载瀚高时精确移除 `/root/.pgpass` 中的瀚高条目并保留原有记录。

---

## 自适应调优与系统基线

cndbgo 在实例初始化前依据宿主机 CPU、内存与目标数据盘类型（SSD/HDD）自动完成系统基线与引擎参数调优：

- **独占档（`dedicated`）**：单库安装默认启用，生产环境要求宿主机内存 ≥ `2048 MiB`。
- **共存档（`coexist`）**：多库安装默认启用（或单库时显式传入 `--profile coexist`），按宿主机总内存 **75%** 计算四库总预算并均分（8 GiB / 16 GiB 主机单库预算分别为 `1536 MiB` / `3072 MiB`），生产环境要求宿主机内存 ≥ `4096 MiB`。在已有实例的主机上继续增装其他数据库时，工具会自动将金仓、瀚高与 `vb_initdb` 初始化的海量实例平滑切换至共存档。

<details>
<summary><strong>展开查看：四库调优细则与 Linux 系统内核基线</strong></summary>

#### 1. 达梦 DM8
- `dminit` 采用 `32 KiB` 页、`32` 页簇与 UTF-8 建库；Redo 日志在 ≥ 16 GiB 独占主机设为 `2048 MiB`，其余独占设为 `512 MiB`，共存档设为 `256 MiB`。
- 按介质 `dminit help` 动态传入受支持的 `AUTO_ADJ_*`、`BUFFER`、`LENGTH_IN_CHAR` 参数：独占档沿用 80% 内存与全核；共存档传入单库内存预算、半数 CPU 核（限 2–64 核）与半预算 `BUFFER`（限 256–4096 MiB）。
- `COMPATIBLE_MODE` 映射：`oracle=2`、`mysql=4`、`pg=7`、`sqlserver=3`、`native=0`；SSD 启用 `DIRECT_IO`；支持 `--case-sensitive Y`。参考：[兼容模式](https://eco.dameng.com/document/dm/zh-cn/faq/faq-oracle-dm8-migrate) · [自动优化](https://eco.dameng.com/document/dm/zh-cn/faq/FAQ_CONFIGURE.html) · [dminit 手册](https://eco.dameng.com/document/dm/zh-cn/pm/dminit-parameters.html)

#### 2. 海量 Vastbase G100
- 兼容模式映射：`oracle=A`、`mysql=B`、`pg=PG`、`sqlserver=MSSQL`。
- 保留原厂 `vastbase_installer --silent` 生成的 OLTP 参数，按独占档（100–500 连接，1/4 主机内存共享缓冲）或共存档（50–200 连接，1/4 单库预算共享缓冲）校准资源，并在 SSD 下设置 `random_page_cost=1.1`、`effective_io_concurrency=200`；当 `max_process_memory` 低于安全启动下限时自动兜底校准 `cstore_buffers`、`wal_buffers` 与 `max_process_memory`。参考：[海量安装手册](https://docs.vastdata.com.cn/zh_CN/VastbaseG100/V3.0.8/1/2a612de177d44d62868ac6a158ad2e35)

#### 3. 电科金仓 KingbaseES 与瀚高 HighGo DB
- 共享缓冲区按单库预算 `25%` 分配（≥ 16 GiB 独占主机提升至 `30%`）；WAL 上限按每 `4096 MiB` 预算配 `1 GiB`（范围 1–16 GiB）；检查点间隔按内存设为 15 或 30 分钟。
- 默认开启自动清理、检查点日志、锁等待日志、临时文件与慢查询诊断；金仓自动合并预加载库 `plsql` 与 `sys_stat_statements`。参考：[金仓并行查询](https://help.kingbase.com.cn/v8/perfor/sql-optimization/sql-optimization-14.html) · [瀚高单机配置](https://www.highgo.com/document/zh-cn/way/Enterprise_alone1.html)

#### 4. Linux 宿主机基线
- 写入 `/etc/sysctl.d/99-cndbgo.conf`（共享内存上限按总内存 75% 换算）、`/etc/security/limits.d/99-cndbgo.conf`（`nofile=1048576`、`nproc=65536`、`stack=32768`、`memlock=unlimited`）以及 `/etc/systemd/logind.conf.d/99-cndbgo.conf`（`RemoveIPC=no`）。
- 当最后一台实例完全卸载后，以上三份基线配置会自动清理还原。

</details>

---

## 全生命周期管理

### 常用运维命令

```sh
cndbgo list                                      # 零网络纯本地查看介质状态（--refresh 主动拉取远端清单）
cndbgo list --arch arm64 --os openeuler:24.03 --json
cndbgo doctor                                    # 检测宿主机系统、ABI、解包能力与默认介质匹配
cndbgo status                                    # 查看实例运行状态、数据目录、端口、凭据与登录方式

sudo cndbgo start | stop | restart <数据库|all>   # 启停与重启（systemd 服务名为 cndbgo-<数据库>.service）
sudo cndbgo license <数据库> ./license.dat        # 校验、替换并热重载授权文件
sudo cndbgo reset <数据库>                        # 按原建库参数重建空实例（请先备份数据）
sudo cndbgo uninstall <数据库|all> [--purge]      # 彻底卸载实例；加 --purge 同步清理介质缓存
```

- **幂等重试与详细诊断**：首次安装中断后重跑同一条 `install` 命令会自动清理残留并重试（已成功实例的数据受保护）；排查底层问题可加 `--verbose` 实时透传原厂日志，完整安装日志位于 `/opt/cndbgo/.state/<引擎标识>.log`。
- **彻底卸载**：`uninstall` 会完整移除 systemd 服务、客户端启动器、程序与数据目录、残留进程及专用系统账号/用户组；卸载全部实例后同步清理三份 `99-cndbgo.conf` 系统基线，同时默认保留 `/opt/cndbgo/license/` 下的授权原件。

### 厂商授权管理与官方入口

| 数据库 | License 目标路径 | 在线应用方式 | 官方下载与授权入口 |
| :--- | :--- | :--- | :--- |
| **达梦 DM8** | 厂商 `bin/dm.key` | `SP_LOAD_LIC_INFO()` | [达梦下载中心](https://eco.dameng.com/download/) |
| **电科金仓** | 厂商 `bin/license.dat` | `sys_ctl reload_license`（企业版内置 180 天试用） | [电科金仓下载中心](https://www.kingbase.com.cn/download.html) |
| **海量 Vastbase** | `/opt/cndbgo/vastbase/etc/license` | `vb_ctl reload` | [海量数据官网](https://www.vastdata.com.cn/) |
| **瀚高 V9.0 企业版** | `/opt/cndbgo/highgo/license/license.dat` | 安装初始化前注入（请预先放置授权原件） | [瀚高下载中心](https://www.highgo.com/download) |
| **瀚高 V4.5 安全版** | 厂商 `etc/hgdb.lic` | `pg_ctl reload`（内置 7 天试用） | [瀚高下载中心](https://www.highgo.com/download) |

<details>
<summary><strong>展开查看：瀚高 V9.0 企业版前置授权步骤</strong></summary>

从 [瀚高下载中心](https://www.highgo.com/download) 申请官方 `license.dat` 后，放置于固定路径或通过 `--license-file` / `--license-dir` 传入：

```sh
sudo install -D -m 0600 ./license.dat /opt/cndbgo/license/highgo/license.dat
sudo cndbgo install highgo
```

若缺失可读的非空授权文件，cndbgo 会提示路径并跳过瀚高下载；在多库安装中其余数据库会继续完成安装，补放授权后再执行 `cndbgo install highgo` 即可。

</details>

---

## 离线部署与内置内网仓库

针对物理断网、政企隔离内网或无公网出口的交付环境，cndbgo 原生内置 **单机离线包打包/校验（`cndbgo bundle`）**、**离线系统运行库补齐（`os-pkgs/`）** 与 **零外部依赖纯 Go 内网离线仓库（`cndbgo serve`）**，同一份离线包既可直接单机解压安装，也可直接作为局域网共享分发源使用。

### 1. 在联网环境打包并校验离线包

打包与校验均为零提权操作（无需 `root`/`sudo`），默认流式读写大体积介质并生成带全文件 SHA256 封印的 `bundle.json` 与自包含 `install.sh`：

```sh
# 按需打包指定数据库（输出 .tar / .tar.gz / .tgz 或直接输出目录）
cndbgo bundle create dm8 vastbase --arch amd64 --os kylin:v10 -o ./cndbgo-offline-amd64.tar

# 在同架构同发行版的 Linux 联网机上，附带收集 OS 运行时依赖（RPM / DEB 闭包）
cndbgo bundle create all --with-os-pkgs -o ./cndbgo-offline-full.tar

# 或导入预先收集好的 RPM / DEB 依赖目录（支持跨平台打包）
cndbgo bundle create dm8 --arch arm64 --os openeuler:24.03 --os-pkgs-dir ./rpm-deps -o ./cndbgo-arm64.tar

# 传输至目标离线环境前/后流式校验完整性（无需提前解压，检测缺失、篡改与路径穿越）
cndbgo bundle verify ./cndbgo-offline-full.tar
```

离线包采用统一的仓库目录结构：

- `bundle.json`：架构、目标系统、数据库清单与包内全部文件的大小及 SHA256 封印。
- `install.sh`：单机断网引导脚本，自动核验架构与 CLI SHA256，兼容 `root`、普通用户 `sudo` 与 `--root` 用户态隔离。
- `manifest.json`、`dist/cndbgo-linux-<arch>`（含 `.sha256`）与 `pkgs/<engine>/...`：仅收录本次打包的已发布介质。
- `os-pkgs/`（可选）：`os-pkgs/manifest.json` 及对应发行版的 `.rpm` / `.deb` 离线系统依赖包。

### 2. 单机彻底断网安装

将离线包拷贝到目标断网机器，解压后直接执行包内 `install.sh`，全程零公网访问，且不会修改宿主机 `/etc/yum.repos.d/` 或 `/etc/apt/sources.list`：

```sh
tar -xf cndbgo-offline-full.tar
cd cndbgo-offline-full

# 仅安装离线 CLI 并写入本地清单缓存
bash ./install.sh cli

# 单机一键断网安装单个或多个数据库（可透传 -d / -m / -v / --license-file 等参数）
bash ./install.sh dm8
bash ./install.sh dm8 vastbase -d /data/dbs

# 安装包内全部数据库，或使用 --root 进入普通用户无提权隔离模式
bash ./install.sh all
bash ./install.sh cli --root ~/cndbgo
```

> 若包内包含 `os-pkgs/`，安装阶段发现缺少运行库时会自动通过 `dnf/yum --disablerepo='*'`、`zypper --no-refresh` 或 `apt-get --no-download`（绝不执行 `apt-get update`）仅从本地离线目录完成补齐。

### 3. 一键拉起内置局域网离线仓库

在内网任意一台拥有该离线包目录的主机上运行 `cndbgo serve`（无需部署 Nginx/Caddy，无需 `root` 权限），即可瞬间为局域网内多台离线机器提供与公网一致的一键安装体验：

```sh
# 解压离线包目录并启动内置 HTTP/1.1 分发站（默认监听 0.0.0.0:8086，自动探测局域网 IP）
cndbgo serve --dir ./cndbgo-offline-full --listen 0.0.0.0:8086

# 如需显式指定对外广播地址（例如经由 NAT 或固定内网域名）
cndbgo serve --dir ./cndbgo-offline-full --listen 0.0.0.0:8086 --advertise http://10.0.10.20:8086
```

内网客户端机器直接执行终端打印出的命令即可完成一键拉起：

```sh
# 1. 从内网仓库拉取 CLI（/get 由服务端动态替换为内网分发源地址）
curl -fsSL http://10.0.10.20:8086/get | bash -s cli

# 2. 24 路 HTTP 206 并发拉取介质并自动按需拉取 os-pkgs/ 离线系统依赖
cndbgo install dm8 --mirror http://10.0.10.20:8086
```

- 内置仓库对 `/dist/*`、`/pkgs/*` 与 `/os-pkgs/*` 原生支持 `HTTP 206 Partial Content` 分片并发下载并强制下发 `Cache-Control: no-store`；`/get`、`/manifest.json`、`/bundle.json` 与 `/healthz` 返回 `no-cache`；严格拒绝路径穿越、目录浏览、隐藏文件、`.part` 临时文件与越界符号链接。

---

## 自建分发站

面向内网或私有交付场景，仓库内 [server/](server/) 目录提供基于 **Caddy 2** 的分发站配置、清单同步工具与对象存储发布脚本：

1. **构建静态 CLI 产物**（需 Go 1.26+）：运行 `bash scripts/package-release.sh`，在 `server/www/dist/` 生成 Linux `amd64` / `arm64` 二进制及 `.sha256` 校验文件。
2. **部署 Caddy 分发站**：
   - Windows 主机可使用管理员 PowerShell 运行 [server/deploy-win.ps1](server/deploy-win.ps1)（内网场景请将 `<LAN_IP>` 替换为实际内网地址，并按需传入 `-DisableCdn` 关闭公网 CDN 跳转；公网生产场景强烈建议配合 `-UseDomain -Domain <your-domain>` 启用自动 HTTPS）：
     ```powershell
     # 公网 HTTPS 分发站（推荐）
     .\server\deploy-win.ps1 -InstallRoot D:\cndbgo -CaddyExe C:\tools\caddy.exe -UseDomain -Domain mirror.example.com

     # 纯离线内网分发站
     .\server\deploy-win.ps1 -InstallRoot D:\cndbgo -CaddyExe C:\tools\caddy.exe -LanAddress <LAN_IP> -LanPort 8086 -DisableCdn
     ```
   - Linux 主机可直接复用 [server/Caddyfile](server/Caddyfile)，通过 `CNDBGO_SITE`、`CNDBGO_WWW`、`CNDBGO_STORAGE` 与 `CNDBGO_CDN` 环境变量配置站点。
3. **导入合法获取的厂商介质并同步清单**（清单同步脚本需 Python 3.6+，R2 发布脚本与测试需 Python 3.9+）：
   ```sh
   python3 server/sync-manifest.py --www /path/to/www --require-all
   ```
   分发站对 `/pkgs/*` 与 `/dist/*` 强制下发 `Cache-Control: no-store` 并支持 `HTTP 206 Partial Content` 分片区间请求，以保障 24 路并发拉取稳定性。如搭配 Cloudflare R2 使用，可通过 `python3 server/publish-r2.py --credentials /path/to/r2.json --enforce-no-store --sync-dist --audit` 同步并核验公网 `HTTP 206` 响应。

---

## 开发与验证

源码编译要求 **Go 1.26+**，脚本与辅助测试要求 **Python 3.9+**。

<details>
<summary><strong>展开查看：本地测试命令与构建金仓 KDF 兼容库</strong></summary>

#### 本地验证与门禁测试

```sh
# Go 单元测试与全生命周期模拟测试（以普通用户在隔离目录运行）
CGO_ENABLED=0 go test -v ./...

# Python 防回退与配置一致性单测
PYTHONDONTWRITEBYTECODE=1 python3 -B -m unittest discover -s tests -p 'test_*.py'

# 编译双架构发布产物并核验 SHA256
bash scripts/package-release.sh
(cd server/www/dist && shasum -a 256 -c cndbgo-linux-{amd64,arm64}.sha256)

# 线上/自建分发站 HTTP 206 与 24 路并发吞吐核验
PYTHONDONTWRITEBYTECODE=1 python3 -B scripts/verify-download-speed.py --mirror https://mirror.example.com --all-published
```

#### 构建金仓 OpenSSL KDF 兼容库

当金仓随包 OpenSSL 与系统库发生 `EVP_KDF_` 符号冲突时，cndbgo 优先使用发行包内匹配的预编译兼容库；不可用时会在生产主机按需补齐编译器并以实例账户现场编译。

如需更新随二进制内嵌的 ARM64 兼容库（`assets/libkdf_shim-linux-arm64.so`），请在支持范围内最低版本 glibc 环境中通过 `CC` 指定 Linux ARM64 交叉编译器运行：

```sh
CC=aarch64-linux-gnu-gcc ./scripts/build-kdf-shim.sh
```

</details>

---

## 许可协议

### 本项目开源协议（GNU AGPL-3.0）

本项目源代码采用 **[GNU Affero General Public License v3.0（AGPL-3.0）](LICENSE)** 开源发布（SPDX 标识：`AGPL-3.0-only`）：

| 使用场景 | 授权要求 | 说明 |
| :--- | :---: | :--- |
| 个人学习、研究、测试与企业内部运维使用 | **免费允许** | 无需公开您业务系统的源码，可直接在 Linux 主机上使用本工具部署与运维数据库 |
| 二次开发、二次打包分发或集成至对外提供的网络服务 / 交付平台 | **须同协议开源** | 无论以二进制分发还是通过网络对外提供修改后的服务，均须按 AGPL-3.0 公开对应完整源代码并保留版权与协议声明 |
| 闭源商业包装、OEM 贴牌售卖或豁免 AGPL-3.0 开源义务 | **需商业授权** | 未经版权方书面商业许可，不得以闭源方式商业包装或转售本软件 |

> **商业授权**：如需将 cndbgo 以闭源方式集成打包、OEM 贴牌售卖或用于需要豁免 AGPL-3.0 传染条款的商业产品，请访问 [cndbgo.cn](https://cndbgo.cn) 或通过 [GitHub Issues](https://github.com/wublabdubdub/cndbgo/issues) 联系版权方获取单独商业许可。

### 第三方组件与厂商介质声明

- 本仓库**不包含**任何数据库厂商安装介质与授权文件。达梦、电科金仓、海量数据与瀚高的数据库软件、安装介质及 License 均归各自厂商所有，遵循对应厂商的最终用户许可协议（EULA）与再分发政策。
- 本项目依赖的 Go 标准库与第三方模块详见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) 与 [go.mod](go.mod)，各自遵循其原始开源协议（BSD-3-Clause / MIT）。

---

<div align="center">
  <sub>Copyright © 2026 cndbgo Contributors · Built for Simplicity on Bare-Metal Linux</sub>
</div>
