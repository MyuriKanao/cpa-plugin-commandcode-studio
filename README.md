<img src="assets/logo.svg" width="72" height="72" alt="">

# Command Code Studio · CLIProxyAPI plugin

[中文](#中文) · [English](#english)

## 中文

[CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)（CPA）的 [Command Code](https://commandcode.ai) 账号插件。

- 插件 ID：`commandcode-studio`
- 提供方 / 凭据类型：`commandcode`
- 请求格式：OpenAI Chat Completions、Anthropic Messages

使用 [Provider API](https://commandcode.ai/docs/provider#session-id) 时，插件优先使用客户端请求头或请求体中的会话 ID，其次使用 CPA 的会话标识。两者都缺失时，插件会尝试根据调用方和首条用户消息推断会话。如果多段对话可能以相同内容开场，请为每段对话设置不同的 `CommandCode-Session-Id`，并在后续请求中复用。

### 功能

- 账号管理：添加、启用 / 停用、编辑备注名 / 模型前缀 / ZDR、删除
- 套餐与额度：5 小时、每周、月度额度，额外余额，请求统计
- 添加账号：浏览器登录（Studio 授权页，复制 API Key）、API Key、auth.json
- 支持 CPA「OAuth 登录」
- 模型管理：每个账号「全部启用」（默认）或「仅所选」

### 安装

要求 `plugins.enabled: true`。

- 插件商店：搜索 `commandcode-studio`
- 自定义商店源：把 `https://raw.githubusercontent.com/MyuriKanao/cpa-plugin-commandcode-studio/main/registry.json` 加入 `plugins.store-sources`
- 手动：将 [Releases](https://github.com/MyuriKanao/cpa-plugin-commandcode-studio/releases) 中 zip 内的库放到 `<plugins.dir>/<os>/<arch>/`

已安装其他提供 `commandcode` 的插件时需先卸载。

### 构建

```sh
CGO_ENABLED=1 go build -trimpath -buildmode=c-shared \
  -ldflags "-s -w -X main.pluginVersion=0.3.7" -o commandcode-studio.so .
go run ./.github/scripts/package-release.go -library commandcode-studio.so \
  -archive commandcode-studio_0.3.7_linux_amd64.zip
```

推送 `vX.Y.Z` 标签后由 `.github/workflows/release.yml` 构建 linux/amd64、linux/arm64、darwin/amd64、darwin/arm64、windows/amd64、windows/arm64 并发布 Release。

### 致谢

感谢 [magpie-community/plugins](https://github.com/magpie-community/plugins) 的 commandcode 插件。

### 许可

MIT，见 [LICENSE](LICENSE)。

## English

[Command Code](https://commandcode.ai) accounts plugin for [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) (CPA).

- Plugin id: `commandcode-studio`
- Provider / credential type: `commandcode`
- Request formats: OpenAI Chat Completions, Anthropic Messages

For the [Provider API](https://commandcode.ai/docs/provider#session-id), the plugin prefers a session ID from the client headers or body, then CPA's session identity. If neither is available, it tries to infer the conversation from the caller and first user message. If chats may start identically, send a distinct `CommandCode-Session-Id` per conversation and reuse it on subsequent turns.

### Features

- Accounts: add, enable / disable, edit label / model prefix / ZDR, delete
- Plans and quota: 5-hour, weekly and monthly quota, extra balance, request counts
- Add account: browser sign-in (Studio approval page, copy the API key), API key, auth.json
- Works with CPA's "OAuth login"
- Models: per account, all enabled (default) or only selected

### Install

Requires `plugins.enabled: true`.

- Plugin store: search for `commandcode-studio`
- Custom store source: add `https://raw.githubusercontent.com/MyuriKanao/cpa-plugin-commandcode-studio/main/registry.json` to `plugins.store-sources`
- Manual: put the library from a [release](https://github.com/MyuriKanao/cpa-plugin-commandcode-studio/releases) zip in `<plugins.dir>/<os>/<arch>/`

Uninstall any other plugin providing `commandcode` first.

### Build

See the commands above. Pushing a `vX.Y.Z` tag builds all platforms and publishes a release.

### Acknowledgements

Thanks to the commandcode plugin in [magpie-community/plugins](https://github.com/magpie-community/plugins).

### License

MIT, see [LICENSE](LICENSE).
