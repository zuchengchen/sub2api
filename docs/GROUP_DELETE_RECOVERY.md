# 分组删除与密钥改绑接口

适用于 0.2.29.3。接口路径含 `/api/v1` 前缀，以下成功响应示例只写 `data`。使用既有安全认证方式。禁止把管理凭据、用户凭据、密钥明文、请求头或完整改绑响应写入脚本日志。

## 管理员核查影响

有删除权限的管理员在分组管理页点击删除，先核对名称、ID、受影响用户数、未删除密钥数和有效订阅数。有密钥或有效订阅时还需勾选确认框。简易模式下仍须先移除分组中的上游账号，复合分组仍不可操作。只读或未获该操作权限的管理密钥不得执行删除。预览与提交均受管理端认证及权限检查。

`GET /api/v1/admin/groups/37/delete-impact` 返回当前清单的摘要。示例数据为虚构值。

```json
{
  "group_id": 37,
  "group_name": "Example",
  "user_count": 3,
  "key_count": 4,
  "active_subscription_count": 1,
  "impact_token": "<本次预览返回的摘要>"
}
```

- 用户数统计未删除密钥和有效订阅的用户并集，同一用户只计一次。
- 密钥数包含停用、已过期和额度耗尽的密钥。历史已删除密钥不计入。
- 有效订阅须未删除、状态为 active 且仍在有效期内。删除任何分组都会同时软删除其全部尚未删除的订阅记录，包括已到期的订阅和转为普通分组前的订阅。仅有效订阅计入确认清单。
- 摘要绑定目标及实际关联清单。相同数量的密钥被替换、订阅续期等也可使摘要变化。响应不包含用户、密钥或订阅明细。

管理员核准本次清单后，向同一 ID 的 `DELETE /api/v1/admin/groups/37` 发送以下 JSON，网关和反向代理须保留 DELETE 请求体。

```json
{"confirm":true,"group_id":37,"impact_token":"<管理员已核准的原摘要>"}
```

成功返回 200，`data.impact` 为实际删除清单的摘要。提交时在数据库事务内锁定目标与关联记录，再核对清单。并发改绑、加入密钥、添加或恢复订阅时，先提交的写入会参与复核，删除成功后的写入无法引用被删分组。分组带有未删除密钥或有效订阅时，旧版无请求体的 DELETE 返回 409 和 `GROUP_DELETE_CONFIRMATION_REQUIRED`。目标、确认标志或清单不匹配返回 409 和 `GROUP_DELETE_IMPACT_CHANGED`。若等待分组锁期间新增了指向删除目标的回退引用，也会返回 409 和 `GROUP_DELETE_IMPACT_CHANGED`。这两种冲突的 `data` 都含当前摘要。即使清单计数和摘要未变，也须重新核对后再确认。无关联密钥及有效订阅时仍可使用无请求体的旧调用，但这些分组的其他级联影响依然存在。简易模式上游账号未解绑时仍返回 `GROUP_NOT_EMPTY`。参数或请求体格式错误返回 400。

### 旧脚本适配

将定时或批量脚本的删除步骤改成两次独立操作。预览步骤展示 ID、名称和三项计数，人工审批记录应绑定该次摘要。执行步骤逐项使用记录中已获批准的目标 ID 和原摘要。以下示意采用已有安全认证的客户端，`approved` 由人工审批流程提供。

```python
def review(client, group_id):
    response = client.get(f"/api/v1/admin/groups/{int(group_id)}/delete-impact")
    response.raise_for_status()
    return response.json()["data"]


def delete_reviewed(client, group_id, approved):
    if approved.get("confirm") is not True or approved.get("group_id") != int(group_id):
        raise ValueError("请先核准本次目标和影响清单")
    response = client.delete(
        f"/api/v1/admin/groups/{int(group_id)}",
        json={"confirm": True, "group_id": int(group_id), "impact_token": approved["impact_token"]},
    )
    if response.status_code == 409:
        raise RuntimeError("删除被拒绝，请重新核查影响并取得批准")
    response.raise_for_status()
```

禁止把预览结果直接自动确认为同意，也禁止收到 409 后自动更新摘要重试。遇到超时或不确定的提交结果，先重新查询分组状态，防止重复提交。

## 用户手动改绑

使用用户登录态进入密钥管理页。表格名称下显示原分组已删除、已停用、缺少有效订阅或权限已撤销等原因。既有失效密钥和以后删除分组留下的密钥都可在此逐个改绑。原本未分组的密钥不属于已删除分组。

1. `GET /api/v1/keys` 读取当前用户的密钥。保留的 `group_id` 是原绑定 ID，分组删除后关联的 `group` 为空。
2. `GET /api/v1/groups/available` 列出当前可选分组。若无资格，请检查订阅或联系管理员。
3. `GET /api/v1/keys/12/rebind-options/48` 校验密钥属于当前用户且有权绑定目标，返回 `from_group_id`、公开的 `group`、`user_rate_multiplier`、`models` 和 `model_rate_overrides`。个人倍率为 null 时使用分组倍率；为 0 时按显式 0 处理。模型级覆盖包含适用的 Luna 最低倍率。目录来自本地分组、平台映射和模型白名单，不主动探测上游。目录、常规倍率与分时及独立媒体倍率供选择时参考，最终可用性与费用仍依请求时的上游状态、模型映射、时段、定价和用量而定。
4. 仅在用户核对并确认后调用 `PUT /api/v1/keys/12`，单独发送以下 JSON。

```json
{"confirm_rebind":true,"from_group_id":37,"group_id":48}
```

提交时重新核验所有权、旧绑定、用户与分组状态、分组访问权限及所需有效订阅。失效绑定绕过确认返回 409 和 `KEY_REBIND_CONFIRMATION_REQUIRED`，旧绑定变化返回 409 和 `KEY_GROUP_CHANGED`，资格不足返回 403。请刷新列表并重新核对。确认请求不能夹带更名、重置、状态、限额或 IP 规则等更改。批量编辑不用于迁移失效绑定。

成功后仅改变绑定并失效原密钥认证缓存，保留原密钥、历史用量、已用额度、并发及速率限制、到期日、IP 规则和状态。停用、过期或耗尽额度的密钥仍需另行处理。并发操作或网络超时后应先重新查询密钥详情。

## 升级与回退

无新增数据库迁移或自动改绑。升级前暂停旧删除脚本，部署后可在隔离环境核对有影响、无影响、审批已过期和无权限样例。生产只做授权范围内的查询与正常操作。回退到旧版后将失去新增删除保护和改绑预览，必须保持删除脚本暂停。已完成的删除和改绑不会随二进制回退而撤销。

### 认证缓存

改绑或删除提交后，本机缓存和 Redis 都会核对查询发起时的版本。失效前取得的旧快照不能回填到新版本。发生版本冲突时，在原认证并发限制内直接复查数据库一次。Redis 仍使用原快照格式，另有至多 4096 个按摘要前缀分组的 `apikey:auth-rev:*` 计数器。多个密钥命中同一前缀只会多一次复查，不会共用权限。

不要单独清除版本计数器。新旧进程混跑时，旧进程无法检查回填版本。批量变更前先确认所有实例已升级，核对认证失效队列、订阅连接和积压。Redis 不可用或意外丢失缓存时，继续检查已有的延迟失效任务与各实例本地缓存过期情况。回退程序能读取原快照，额外的版本计数器可保留。
