# 发布流程要增加的步骤

给发布手册用。0.7.0 是第一个能自动更新的版本，它自己仍要用户手动安装，上线时**不推送、不停用旧版**。

## 0.7.0

| 步骤 | 增加的内容 |
|---|---|
| 构建前 | 用户已按 [keys.md](keys.md) 生成两把密钥，`internal/update/release_keys.txt` 已提交。`go run ./cmd/accts-sign keys` 应列出 `main` 和 `backup` |
| 构建 | `build-macos.sh`、`build-windows.sh` 没有公钥会直接失败。不要设置 `ACCTS_LOCAL_BUILD` |
| 打包 | `accts-release` 加 `-self-update`。它会检查每个程序里确实有这两把公钥，并写出 `release/release-700.json` |
| 签名 | 由用户本人在终端运行（见下）。得到 `release/signed/700.json` |
| 核对 | `go run ./cmd/accts-sign verify -dir "$OUT/release"`，末行「签名和文件都正确」 |
| 上传 | `signed/` 和 `release-700.json` 随发布目录一起上传。`signed/` 不能通过 `/downloads/` 访问 |
| 切换后检查 | 见下 |
| 归档 | 把 Windows 程序也存进 `dist/prev-releases/0.7.0/windows-amd64/OliverACCTS.exe` 和 `windows-arm64/`，下一版做增量要用 |

```bash
~/OliverACCTS-keys/accts-sign sign -private ~/OliverACCTS-keys/main.json -dir "$OUT/release"
```

0.7.0 没有客户端会自动安装，签它是为了在需要之前先走通一遍。

### 切换后检查

```bash
curl -fsS https://accts.nevas.dev/api/releases/policy          # {"build":0}
curl -fsS https://accts.nevas.dev/api/releases/signed/700 | python3 -c 'import json,sys;print(json.load(sys.stdin)["format"])'
curl -s -o /dev/null -w '%{http_code}\n' https://accts.nevas.dev/api/admin/client-updates   # 401
```

生产数据库：应有表 `client_devices`，`meta` 里没有 `client_updates`。管理后台「设备 → 客户端更新」应显示要求版本为「无」，0.7.0 没有「签名或文件不正确」的提示。

## 以后每个版本

1. 照上面构建、打包、签名、核对。`-prev-dir` 里要有 0.7.0 起的 Mac 应用和 Windows 程序。
2. 新版本不能直接从很旧的版本升级时，加 `-min-build <构建号>`。更旧的客户端会提示手动安装。
3. 演练：从上一版更新到新版，再确认上一版能读新版写过的数据（[3.3](README.md#33-替换看护换回)）。
4. **发布目录要保留还在用的旧版本。** 切换会整个替换 `releases/`，所以新的发布目录里要带上线上正在要求的版本的 `signed/<构建号>.json` 和它引用的 `files/`、`deltas/`。缺了就没有人能更新到它，不过也不会锁定任何人。
5. 上线后在管理后台先推给试用用户。Mac 和 Windows 各有一台成功后，再推给所有人，观察一小时。

## 回退

- **客户端有问题**：点「暂停推送」。没更新的电脑继续用原来的版本。已更新的不会退回，尽快发构建号更高的修复版。
- **服务器退回 0.6.0**：客户端问不到更新信息，按「服务器取不到文件」处理，不锁定任何人。数据库照现有办法恢复切换前的快照。
- **不要**重新使用已经签过名的构建号。
