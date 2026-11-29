# Morde iOS 系统推送：配置与验收

## 配置

默认关闭；关闭时站内通知不受影响，Portal 不启动推送处理器、不公开 `ios_push_notifications_v1`。

```yaml
ios_push:
  enabled: false
  environment: sandbox       # TestFlight/App Store 签名使用 production；需匹配当前真机包的签名
  team_id: MYTEAM1234         # 示例，不是真实凭据
  key_id: MYKEY12345          # 示例，不是真实凭据
  key_file: /run/secrets/apns-signing-key.p8
  topic: com.example.morde   # 对应签名的 Bundle ID
```

1. 在隔离测试环境应用数据库迁移 00290；不自动迁移。
2. 配置与 Bundle ID、签名环境一致的 APNs P-256 `.p8`。由部署环境安全读入私钥，不放仓库、聊天、构建产物或日志。Apple [APNs Provider 文档](https://developer.apple.com/documentation/usernotifications/sending-notification-requests-to-apns)。
3. 打开 sandbox 配置，使用有正确推送 entitlement 的签名包。在 iPhone 内显式启用；未启用前不登记。
4. 暂停发送时关闭服务配置，站内通知继续工作。需要彻底撤回设备授权时，关闭应用的推送设置并确认服务已删除登记，或撤销对应安装凭据；已有 APNs 接收的通知无法撤回。

## 工作方式

- 从已经提交的站内通知 stream 读取；按已验证的原生安装单独消费，从订阅时的水位开始，不补历史、不复制正文。推送失败或积压不阻塞 DSH、站内消息发布或回执。
- 只处理任务完成、等待审批、等待回答。工作领取后，发送前重核账号、安装期限、项目会员、任务修订、审批/提问状态。无权进入会话或过期时不发。网络边界不能原子撤销已在途的请求，点击后仍须重新读取和授权。
- 推送仅有通用文字及服务、账号、通知三项不透明标识。设备 token 保存在 Portal 数据密钥加密的列中，不显示或记录。
- 同一安装用持久进度、版本租约和有界重试处理重复执行。APNs 采用事件 ID 折叠；APNs 接收不代表设备收到，折叠与租约也不能提供操作系统层恰好一次的保证。原会话消息仍由既有发布幂等机制负责。
- 完成提醒来自已持久化的任务结果事件。跨模型的回复汇总可能仍在进行；锁屏不宣称回复已发布，点开后从原聊天重新读取并等待当前结果。
- 首版任务型事件遵循既有通知收件人契约，不扩大送达对象。

## 测试顺序

1. 本地运行 `go test ./internal/push ./internal/api -run 'APNs|IOSPush'`，及隔离 PostgreSQL 的 `go test ./internal/store/postgres -run PostgresIOSPush`，不接触真实 APNs。
2. Sandbox 真机：PC 发起后关闭；分别触发等待审批、等待回答、完成。锁屏观察通用通知，冷启动点开原个人/项目会话后确认动作和最终结果；记录 APNs 接收、设备出现、点击落点三个阶段。隔离环境用 `cloudhost_ios_push_provider_outcomes_total{outcome="accepted"}` 的变化辅助核对第一阶段，指标不含用户或设备标签。
3. 重试、重复回执、离线恢复、权限拒绝、换账号、登出、撤权、过期审批和旧任务修订失败关闭。关闭推送后站内通知与历史仍可用。
