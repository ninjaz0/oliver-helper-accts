package server

import (
	"encoding/csv"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/ninjaz0/oliver-helper-accts/internal/store"
)

func (s *Server) registerFinanceRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/admin/finance", s.requireAuth(true, s.financeRead))
	mux.HandleFunc("POST /api/admin/finance", s.requireAuth(true, s.financeWrite))
}
func (s *Server) financeWrite(w http.ResponseWriter, r *http.Request, a authCtx) {
	w.Header().Set("Cache-Control", "no-store")
	var in struct {
		Items []store.FinanceRecord `json:"items"`
	}
	if !decodeStrict(w, r, &in, "请检查财务记录", 256<<10) {
		return
	}
	reply(w, map[string]bool{"ok": true}, s.store.SaveFinance(r.Context(), in.Items, a.actor()))
}
func (s *Server) financeRead(w http.ResponseWriter, r *http.Request, _ authCtx) {
	w.Header().Set("Cache-Control", "no-store")
	q := r.URL.Query()
	report, err := s.store.Finance(r.Context(), q.Get("from"), q.Get("to"), q.Get("prev"), q.Get("prevTo"))
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	switch q.Get("view") {
	case "accounts":
		n, _ := strconv.Atoi(q.Get("offset"))
		cards, total := report.Accounts(q.Get("filter"), q.Get("id"), max(n, 0))
		reply(w, map[string]any{"cards": cards, "total": total}, nil)
	case "csv":
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="finance-`+report.From+"-"+report.To+`.csv"`)
		financeCSV(w, report)
	default:
		reply(w, report, nil)
	}
}

func financeCell(s string) string {
	if t := strings.TrimSpace(s); t != "" && strings.ContainsAny(t[:1], "=+-@") {
		return "'" + s
	}
	return s
}
func financeCSV(w http.ResponseWriter, r *store.FinanceReport) {
	_, _ = w.Write([]byte("\xef\xbb\xbf"))
	out := csv.NewWriter(w)
	defer out.Flush()
	out.UseCRLF = true
	money := store.Yuan
	_ = out.Write([]string{"项目", "日期或商品", "销量", "收入", "返利抵扣", "账号成本", "号池成本", "货损", "上家赔回", "其他成本", "手续费", "成本合计", "利润或毛利", "未填成本", "待核对"})
	emit := func(kind, name string, v store.FinanceTotals, missing, issues string) {
		_ = out.Write([]string{kind, financeCell(name), strconv.FormatInt(v.Sold, 10), money(v.Income), money(v.Bonus), money(v.Account), money(v.Pool), money(v.Loss), money(v.Recovered), money(v.Other), money(v.Fees), money(v.Cost), money(v.Profit), missing, issues})
	}
	emit("合计", r.From+" 至 "+r.To, r.Total, strconv.Itoa(r.Missing), strconv.Itoa(len(r.Issues)))
	for _, d := range slices.Sorted(maps.Keys(r.Days)) {
		emit("每日", d, *r.Days[d], "", "")
	}
	for _, id := range slices.Sorted(maps.Keys(r.Products)) {
		p := r.Products[id]
		emit("商品", p.Name, p.FinanceTotals, strconv.Itoa(p.Missing), "")
	}
	_ = out.Write([]string{"货损日期", "账号编号", "订单编号", "原因", "本期原损失", "本期赔回", "本期净货损"})
	for _, c := range r.Losses {
		gross, net := money(c.Gross), money(c.Gross-c.Recovered)
		if !c.NoCharge && c.Cost.Amount == nil {
			gross, net = "未填", "未填"
		}
		_ = out.Write([]string{c.Lost, financeCell(c.ID), financeCell(c.Order), financeCell(c.Reason), gross, money(c.Recovered), net})
	}
	_ = out.Write([]string{"日期", "收支", "名称", "分类", "金额", "备注"})
	for _, e := range r.Entries {
		kind := "其他成本"
		if e.Kind == "income" {
			kind = "其他收入"
		}
		_ = out.Write([]string{e.Date, kind, financeCell(e.Name), financeCell(e.Category), money(*e.Amount), financeCell(e.Note)})
	}
}
