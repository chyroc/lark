# Client assertion 鉴权

通过 `lark.New` 的 option 注入已创建的凭证 Provider：

```go
client := lark.New(
    lark.WithAppCredential(appID, appSecret),
    lark.WithClientAssertionProvider(credentialsProvider, audience),
)
```

需要租户 token 的 API 会自动读取 client assertion，换取 tenant access token，
并设置 Authorization 请求头。`Auth.GetTenantAccessToken` 使用同一流程。
AppID 来自 `WithAppCredential`，audience 填域名，不带协议和路径。

`lark.ClientAssertionProvider` 是公开的
`github.com/larksuite/oapi-sdk-go/v3/core.ClientAssertionProvider` 的类型别名：

```go
type ClientAssertionProvider interface {
    RetrieveToken(ctx context.Context, audience string) (*larkcore.Token, error)
}
```

任何具备相同方法签名的类型都能实现这个接口，无需显式声明。Provider 由
调用方创建并传给 `lark`；可以使用现有实现，也可以自定义凭证来源。

Provider 的创建、运行环境配置、凭证准备和生命周期均由调用方管理。

Provider 返回的 `TargetInfo` 决定直连或代理路径。成功取得的租户 token 按
`expires_in` 缓存，并提前 30 秒重新获取；失败结果不缓存。客户端之间各自
保存配置和 token 缓存，租户 clone 继承原客户端配置。

未配置该 option 时，继续使用原有 AppID/AppSecret 鉴权。显式传入的
user access token 保持优先级。Client assertion 模式支持自建应用。
