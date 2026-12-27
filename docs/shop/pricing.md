# 计价接口

2026-12-26 · 会员等级（21）、优惠券（23）、礼品码、邀请进度条（24）和拼团（22）都已照这里接上

全店只有一个函数决定价格。各功能只提供「我这里减多少」或「我这里卖多少」，自己不算最终价，也不在网页上算。

## 规则

1. **你的价格** = 普通价、价格组价、会员价里最低的。一样低时按这个顺序取前面的。会员没开放给这个人时照旧：有组价就付组价，即使它高于普通价，也没有会员价。
2. 普通购买和续费：你的价格最多再减一张券。
3. 拼团：按拼团价，不看会员价，不能用券，不能续费。
4. 礼品码：按买的人的你的价格，不能用券，不能拼团。
5. **最低成交价**限制会员价、券和拼团价，拼团价按开团时的那个算。它不限制价格组价：老用户的固定价格本来就低于它时照旧，只是不能再减。不设时是 1 分。

## 函数

放在 `internal/store/pricing.go`，取代现在的 `priceFor`。

```go
// pricingTx reads what the prices of one user depend on: group, level, level
// prices, floors and the switch. Once per request, in the caller's transaction.
func (s *Store) pricingTx(q reader, tenant string) (pricing, error)

// quote is the only function that decides a price. It neither reads nor writes.
func (v pricing) quote(p Product, o offer) (Quote, error)

type offer struct {
	gift   bool
	coupon *couponOffer // 23: id, name, amount
	team   *teamOffer   // 22: id, name, price, floor (as they were when the team was started)
}

type Quote struct {
	List int64 // 普通价
	Base int64 // 没有会员时这个人的价：普通价或组价
	Own  int64 // 你的价格，拼团时也算出来，供比较
	Pay  int64 // 实际要付的，也是扣的钱

	Kind, KindID, KindName string // Pay 或 Own 的来源：""、group、level、team
	CouponID, CouponName   string
	CouponOff              int64 // 实际减掉的，被最低成交价挡住的部分不算
}
```

计算顺序，`p.Price` 是普通价：

```
没开放  own = 组价，没有组价就是普通价
开放后  own = min(普通价, 组价, max(会员价, 最低成交价))
limit = min(最低成交价, own)
拼团  pay = max(拼团价, 开团时的最低成交价)
用券  pay = max(own - 券, limit)，减不动就拒绝，券不消耗
其他  pay = own
```

拼团只用于独享账号，不是的返回 `offer_conflict`。开团时把拼团价和最低成交价（没设就是 1 分）存进团里，`teamOffer` 从那里取，不用当前的。这样开团后调高最低成交价，同一个团里的人付的仍一样多。`Own` 照旧按当前的算。

`offer` 组合不允许时返回 `offer_conflict`，减不动返回 `coupon_no_use`。拼团价不低于 `Own` 时拼团返回 `team_no_use`，商品上也不显示。券是否属于这个人、过期、适用商品，在构造 `couponOffer` 时由 23 检查，拼团同理由 22 检查，`quote` 只管钱。

## 在哪里调用

| 入口 | 现在的代码 | 做法 |
| --- | --- | --- |
| 网页商店、首页续费按钮、钱包、客户端商店 | `productsFor`，`levelView` 用同一个函数算各等级的价 | 一次 `pricingTx`，每件商品 `quote(p, offer{})` |
| 用余额下单（网页、客户端） | `placeOrderTx` | 事务里重算，`Pay` 和提交的 `price` 不同就返回 `price_changed` |
| 支付宝直接购买，开付款单 | `tryPurchaseTx` → `placeOrderTx` | 同上，得到的 `Quote` 随付款单保存 |
| 支付宝到账 | `settleTx` → `placeOrderTx` | 见「锁定」 |
| 买礼品码 | 礼品码自己的事务 | `quote(p, offer{gift: true})`，同样核对提交的 `price`。兑换不计价 |
| 开团、参团 | 拼团自己的事务 | `quote(p, offer{team: …})`，同样核对提交的 `price` |
| 选券后看价格 | `priceTx` | 商品接口已经带上每张能用的券和用它的价（`coupons`），网页只显示，不自己减。单独查一件用 `POST /api/shop/quote`，返回你的价格、减多少、实付，不返回普通价 |

`OrderRequest` 有 `coupon`。`Checkout.what()` 只在有券时加上 ` coupon=…`，否则旧请求的编号会对不上。`TopupPurchase.same` 也要比较券，换了券就换一张付款单。

24 不碰计价。奖励用券就调用 23 的发券，用钱就走现有余额流水。

## 锁定

付款单打开时的报价算数。到账时：

- 普通价没变：按付款单上的 `Pay` 和来源成交，即使这几分钟里等级、组价、会员价或最低成交价变了，或者券刚过期。
- 普通价变了：按现在的规则重新算这个人的价。和付款单上的一样就照样成交（例如他按组价买，组价没变），不同才不下单，钱留在余额，券退回。
- 商品名称、类型、套餐、天数变了：不下单，钱留在余额，券退回。
- 续费：照现有规则，总是按付款时的条件成交。
- 拼团：参团按团的条件，开团按付款单上的条件，见[三人拼团](group-buy.md#价格怎么接)。
- 超过 40 分钟、限购、缺货：照现有规则。
- 没有保存报价的旧付款单：照现有做法重算，不同就不下单。

以前组价在付款途中变化会不下单，现在按报价成交，只会更宽。这一条不看会员开关。不改的话，客户的另一单刚好让他升级，这一笔就会付了款却买不成。

用余额付款没有间隔，不锁定，提交时价格不同就拒绝，页面重新读取。

## 保存

```sql
CREATE TABLE product_floors (
    product_id TEXT PRIMARY KEY REFERENCES shop_products(id) ON DELETE CASCADE,
    price INTEGER NOT NULL CHECK(price>0)
);
-- What was agreed. ref is an order, a payment or a gift code.
CREATE TABLE price_quotes (
    ref TEXT PRIMARY KEY,
    list INTEGER NOT NULL, base INTEGER NOT NULL, own INTEGER NOT NULL, pay INTEGER NOT NULL CHECK(pay>0),
    kind TEXT NOT NULL DEFAULT '', kind_id TEXT NOT NULL DEFAULT '', kind_name TEXT NOT NULL DEFAULT '',
    coupon_id TEXT NOT NULL DEFAULT '', coupon_name TEXT NOT NULL DEFAULT '', coupon_off INTEGER NOT NULL DEFAULT 0
);
```

- `saveQuoteTx(tx, ref, q)` 和写订单、付款单、礼品码在同一个事务。写后不改。名称存当时的，等级改名、券删除不影响。
- `shop_orders.cash+bonus` 仍是成交价，等于 `pay`。退款、返利、会员消费都只看它，不看 `price_quotes`。
- 来源是价格组时，`group_id`、`group_name` 照旧写，旧版后台看得懂。没有快照的旧订单照旧显示。
- 券的「占用」就是还会下单的付款单上记着的 `coupon_id`，不另存，付款单结束就等于放回。`placeOrderTx` 写完订单后消耗，记在 `coupon_uses`。没交付就取消的退回，见[优惠券](coupons.md)。

## 返回给网页和客户端

`GET /api/shop` 和 `GET /agent/v1/shop` 的商品：

| 字段 | 内容 |
| --- | --- |
| `price` | 你的价格，含义不变，下单时原样提交 |
| `listPrice`、`listName`、`priceName` | 来源是会员价时才有：没有会员时的价（`Quote.Base`）、它的叫法、等级名。没有组价的人是普通价，叫「普通价」。有组价的人是组价，叫「原价」。组价高于普通价的人没有前两个，等级表和升级提示里也没有这件商品，只有实际成交价 |
| `special` | 来源是价格组时为真，含义不变 |
| `coupons`、`ownName` | 有能用的券时才有：每张券的 `id`、减多少 `off`、用它的价 `price`，减得最多的在前。`ownName` 是 `price` 的叫法（普通价、弦月价、老用户价，或有组价但没按组价付的人的「原价」）。客户端商店没有这两项 |

有组价的人看不到普通价，沿用「用户只能看到自己的价格」，新加的字段和文字也要守住这一条。`price_quotes` 里的 `list` 只给管理员看。旧网页和现在的客户端只读 `price`，不用改。

付款确认统一这样列，没有的行不显示：普通价（或原价）、弦月优惠、优惠券、价格。拼团是普通价（或原价）、拼团优惠、价格。网页用 `web/levels.js` 的 `priceParts(商品, 券)`。没有会员优惠时，用券的第一行是 `ownName`。

## 给各功能的约定

- `pricing.floors` 已经在会员开关之外读取，拼团直接用。没有券、会员没开放时它不影响任何价格。
- **不要给 `tenants` 加字段。** 上一版服务端看到不认识的 `tenants` 字段会拒绝启动，就退不回去了。新数据都放新表，引用商品的外键写 `ON DELETE CASCADE` 或自己处理好，否则退回旧版后删不了商品。
- 开关各自一个 `shop_settings` 键（0 不开放，1 只给内测用户，2 所有人），用 `featureOpen(q, key, tenant)` 判断，各走自己的接口，放在各自的后台页面里，保存时带上读到的版本，在事务里核对，不加进 `ShopSettings`，免得几个分支都改同一段。
- 后台请求里影响价格的字段，缺失、`null`、个数不对都拒绝，只有明确传 0 才清空。
- 会员消费由 `spentTx(q, tenant)` 一处加总。礼品码接上时把付钱的人那一份加进这里。
- 后台页面都放在「商店 → 优惠」里：价格组、会员、优惠券、拼团、礼品码，按这个顺序。21 做好外壳，各功能往 `web/admin/shop.js` 的 `deals` 里加一项和自己的页面，合并上线前不加。
- 「兑换」窗口和 `/api/shop/redeem`、`/redeem/look` 已有，按 `kind` 区分。商品接口的 `redeem` 为真时商店显示入口，礼品码接上时一起决定它。
