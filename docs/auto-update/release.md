# 发布流程要增加的步骤

给发布手册用。0.7.0 是第一个能自动更新的版本，它自己仍要用户手动安装，上线时不推送。没有构建号的旧版客户端无法再登录或连接，请保留版本查询和安装包下载。

## 0.7.0

| 步骤 | 增加的内容 |
|---|---|
| 构建前 | 用户已按 [keys.md](keys.md) 生成两把密钥，`internal/update/release_keys.txt` 已提交。`go run ./cmd/accts-sign keys` 应列出 `main` 和 `backup` |
| 构建 | `build-macos.sh`、`build-windows.sh` 没有公钥会直接失败。不要设置 `ACCTS_LOCAL_BUILD` |
| 打包 | `accts-release` 加 `-self-update`。它会检查每个程序里确实有这两把公钥，Windows 程序用的是去掉标记的 Wails（只有 `build-windows.sh` 会这样构建），并写出 `release/release-700.json` |
| 签名 | 构建、校验和 CI 全部通过后，由执行发布的代理运行 `accts-sign sign -keychain -version 0.7.0 -build 700`，见 [keys.md](keys.md#每次发布时签名)。日常密钥用不了时由用户本人用备用密钥签。得到 `release/signed/700.json`。签名不等于可以发布 |
| 核对 | `go run ./cmd/accts-sign verify -dir "$OUT/release"`，末行「签名和文件都正确」。签名和核对都会解压每个文件，并确认客户端内置的公钥一致 |
| 上传 | `signed/` 和 `release-700.json` 随发布目录一起上传。`signed/` 不能通过 `/downloads/` 访问 |
| 切换后检查 | 见下 |
| 归档 | 把 Windows 程序也存进 `dist/prev-releases/0.7.0/windows-amd64/OliverACCTS.exe` 和 `windows-arm64/`，下一版做增量要用 |

0.7.0 没有客户端会自动安装，签它是为了在需要之前先走通一遍。

### 切换后检查

```bash
curl -fsS https://accts.nevas.dev/api/releases/policy          # {"build":0}
curl -fsS https://accts.nevas.dev/api/releases/signed/700 | python3 -c 'import json,sys;print(json.load(sys.stdin)["format"])'
curl -s -o /dev/null -w '%{http_code}\n' https://accts.nevas.dev/api/admin/client-updates   # 401
```

生产数据库：应有表 `client_devices` 和 `client_refused`，`meta` 里没有 `client_updates`。管理后台「设备 → 客户端更新」应显示要求版本为「无」，0.7.0 没有「签名或文件不正确」的提示。

### 切换前的检查

`cmd/accts-release/carry_signed.py` 随上传的文件一起带到服务器，在停服、备份之后，替换 `releases/` 之前运行：

```bash
python3 -I carry_signed.py <备份出来的 accts.db> <线上 releases 目录> <新 releases 目录>
```

- 从数据库读出管理员推送过、客户端仍可能需要的版本，把缺少的签名文件和它引用的文件从线上目录复制到新目录，逐个核对大小和 SHA-256。
- 缺少、损坏或同一构建号内容不同，都以非零状态结束，必须停止发布。加 `--check` 只检查，不复制。
- 0.7.0 首次上线没有推送过任何版本，输出 `signed releases OK: none has been pushed`，正常通过。
- 脚本从已停服的数据库快照读取，不要对正在写入的数据库运行。运行后把新增文件的属主和权限设成与目录里其他文件相同。

## 以后每个版本

1. 照上面构建、打包、签名、核对。`-prev-dir` 里要有 0.7.0 起的 Mac 应用和 Windows 程序，`accts-sign sign` 和 `verify` 也要带上同一个 `-prev-dir`。
2. 新版本不能直接从很旧的版本升级时，加 `-min-build <构建号>`。更旧的客户端会提示手动安装。
3. 演练：从上一版更新到新版，再确认上一版能读新版写过的数据（[3.3](README.md#33-替换看护换回)）。
4. **发布目录要保留还在用的旧版本。** 切换会整个替换 `releases/`。切换脚本在替换之前运行下面的检查，失败就停止，见[切换前的检查](#切换前的检查)。
5. 上线后在管理后台推送测试版给内测用户。Mac 和 Windows 各有一台成功后，点「转为正式版」推给所有人，观察一小时。

## 回退

- **客户端有问题**：点「暂停推送」。没更新的电脑继续用原来的版本。已更新的不会退回，尽快发构建号更高的修复版。
- **服务器退回 0.6.0**：客户端问不到更新信息，按「服务器取不到文件」处理，不锁定任何人。数据库照现有办法恢复切换前的快照。
- **不要**重新使用已经签过名的构建号。
