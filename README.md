<div align="center">

<br />

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg" />
  <source media="(prefers-color-scheme: light)" srcset="docs/assets/logo-light.svg" />
  <img alt="cndbgo — One Binary · Four Engines · Zero Friction" src="docs/assets/logo-dark.svg" width="420" />
</picture>

<br />

### 一行命令，驭繁为简。

**面向 Linux 的国产数据库零依赖一键部署与全生命周期管理工具**

<br />

<p>
  <a href="https://cndbgo.cn"><img src="https://img.shields.io/badge/version-v0.2.0-0f172a?style=flat-square&labelColor=1e293b" alt="Version v0.2.0" /></a>
  <img src="https://img.shields.io/badge/Linux-amd64%20%7C%20arm64-0f172a?style=flat-square&labelColor=1e293b" alt="Linux amd64 | arm64" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-AGPL--3.0-0d9468?style=flat-square&labelColor=0f172a" alt="GNU AGPL-3.0" /></a>
  <a href="https://cndbgo.cn"><img src="https://img.shields.io/badge/docs-cndbgo.cn-0d9468?style=flat-square&labelColor=0f172a" alt="cndbgo.cn" /></a>
</p>

<p>
  <a href="https://cndbgo.cn"><strong>官方网站与完整文档 ↗</strong></a>
  &nbsp;·&nbsp;
  <a href="#快速开始">快速开始</a>
  &nbsp;·&nbsp;
  <a href="#支持数据库">支持数据库</a>
  &nbsp;·&nbsp;
  <a href="#常用命令">常用命令</a>
  &nbsp;·&nbsp;
  <a href="#开源协议">开源协议</a>
</p>

</div>

---

## 为什么选择 cndbgo

- **零依赖单二进制**：纯 Go 静态编译，自动匹配系统架构与介质、自动补齐运行库并校验 SHA256。
- **开箱即用调优**：单库默认独占调优，多库自动按共存档分配内存，自动配置系统内核基线。
- **优雅运维体验**：自动注册系统服务与本机免密客户端，支持在线换授权、一键重置与无残留彻底卸载。

---

## 快速开始

在具备 `root` 或 `sudo` 权限的 Linux 终端中执行：

```sh
# 1. 安装 CLI（推荐先查看本机支持的介质再按需安装）
curl -fsSL https://cndbgo.cn/get | bash -s cli
cndbgo list

# 2. 按需安装单库或多库
cndbgo install dm8
cndbgo install dm8 kingbase

# 或一步完成：直接一键部署指定数据库 / 全部四库
curl -fsSL https://cndbgo.cn/get | bash -s dm8
curl -fsSL https://cndbgo.cn/get | bash
```

> 使用 `wget` 可替换为 `wget -qO- https://cndbgo.cn/get | bash`。  
> 安装完成后，直接执行 `disql`、`ksql`、`vsql` 或 `psql` 即可本机免密登录；初始凭据保存在 `/opt/cndbgo/.state/<引擎>.credentials`（`0600` 权限）。

---

## 支持数据库

全面支持银河麒麟 V10、openEuler 22.03/24.03、Rocky Linux 9、CentOS 7、Ubuntu 22.04（`x86_64` / `aarch64`）。

| 数据库 | 标识 | 版本（**默认**） | 支持兼容模式 | 默认端口 | 本机客户端 |
| :--- | :--- | :--- | :--- | ---: | :--- |
| **达梦 DM8** | `dm8` | **DM8** | `oracle` · `mysql` · `pg` · `sqlserver` · `native` | `5236` | `disql` |
| **电科金仓 KingbaseES** | `kingbase` | **V9** · V8 | `oracle` · `mysql` · `pg` · `sqlserver` | `54321` | `ksql` |
| **海量 Vastbase G100** | `vastbase` | **V3.0** · V2.2 | `oracle` · `mysql` · `pg` · `sqlserver` | `54322` | `vsql` |
| **瀚高 HighGo DB** | `highgo` | **V9.0** 企业版 · V4.5 安全版 | `pg` | `5866` | `psql` |

> **瀚高提示**：安装默认的 V9.0 企业版前请将官方 `license.dat` 放至 `/opt/cndbgo/license/highgo/license.dat`（或通过 `--license-file` 指定）；体验 7 天自带试用版可使用 `cndbgo install highgo -v4.5`。

---

## 常用命令

```sh
# 指定大版本（-v）、兼容模式（-m）与自定义数据盘（-d）
cndbgo install kingbase -v8 -m mysql
cndbgo install vastbase -v2.2 -m pg -d /mnt/nvme/vb

# 查看介质、环境自检与运行状态（含数据目录、端口与连接命令）
cndbgo list
cndbgo doctor
cndbgo status

# 实例启停、在线更新授权、重建与彻底卸载
cndbgo start | stop | restart <数据库|all>
cndbgo license <数据库> ./license.dat
cndbgo reset <数据库>
cndbgo uninstall <数据库|all> --purge
```

---

## 更多文档与进阶指南

离线打包部署（`cndbgo bundle` / `cndbgo serve`）、四库自动调优策略、自建内网分发站与厂商官方授权入口，请访问官方网站查阅完整指南：

👉 **[https://cndbgo.cn](https://cndbgo.cn)**

---

## 开源协议

- 本项目源代码采用 **[GNU Affero General Public License v3.0（AGPL-3.0）](LICENSE)** 开源发布。个人学习与企业内部运维可免费使用；如对本项目进行二次修改、重新打包分发或对外提供网络服务，须遵循 AGPL-3.0 协议公开对应源码。如需闭源商业包装或单独商业授权，请通过 [cndbgo.cn](https://cndbgo.cn) 或 [GitHub Issues](https://github.com/wublabdubdub/cndbgo/issues) 联系。
- 本仓库不包含任何数据库厂商安装介质与授权文件，各厂商介质及 License 遵循对应厂商的官方授权条款；第三方 Go 依赖许可详见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。

---

<div align="center">
  <sub>Copyright © 2026 cndbgo Contributors · <a href="https://cndbgo.cn">cndbgo.cn</a></sub>
</div>
