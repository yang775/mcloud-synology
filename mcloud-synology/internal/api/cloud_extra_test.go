package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 2.0.29 新增的三组接口：回收站、收藏、全盘搜索。
// 这里用一个假云端把这几个路径的请求/响应都跑一遍，锁住字段名（与移动云盘接口文档一致）。

func fakeCloudForExtras(t *testing.T, seen *map[string]map[string]any) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	record := func(name string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if seen != nil {
				(*seen)[name] = body
			}
			w.Header().Set("Content-Type", "application/json")
			switch name {
			case "recycle":
				_, _ = w.Write([]byte(`{"code":"0000","data":{"data":{"items":[
					{"fileId":"R1","name":"old.iso","type":"file","size":100,"updatedAt":1765000000000,"namePath":["backup","iso"]},
					{"fileId":"R2","name":"tmpdir","type":"folder"}
				],"nextPageCursor":""}}}`))
			case "bookmark":
				_, _ = w.Write([]byte(`{"code":"0000","data":{"items":[
					{"fileId":"B1","name":"keep.txt","type":"file","size":7}
				]}}`))
			case "search":
				_, _ = w.Write([]byte(`{"code":"0","total":"2","rows":[
					{"fileId":"S1","fileName":"win11.iso","fileSize":6442450944,"namePath":["backup"]},
					{"fileId":"S2","fileName":"win10.iso","fileSize":1,"namePath":"/iso/old"}
				]}`))
			default:
				_, _ = w.Write([]byte(`{"code":"0000"}`))
			}
		}
	}
	mux.HandleFunc("/hcy/recyclebin/list", record("recycle"))
	mux.HandleFunc("/hcy/recyclebin/batchRestore", record("restore"))
	mux.HandleFunc("/hcy/recyclebin/clear", record("clear"))
	mux.HandleFunc("/hcy/bookmark/listFiles", record("bookmark"))
	mux.HandleFunc("/hcy/bookmark/addFiles", record("bookmarkAdd"))
	mux.HandleFunc("/hcy/bookmark/removeFiles", record("bookmarkDel"))
	mux.HandleFunc("/search/SearchFile", record("search"))
	return httptest.NewServer(mux)
}

func TestRecycleBookmarkSearch(t *testing.T) {
	seen := map[string]map[string]any{}
	srv := fakeCloudForExtras(t, &seen)
	defer srv.Close()

	c := New("acct", "t", "u1", srv.URL)
	c.PersonalURL = srv.URL
	c.Router = map[string]string{"personal": srv.URL, "search": srv.URL, "user": srv.URL}
	ctx := context.Background()

	list, _, err := c.RecycleList(ctx, "", 20)
	if err != nil {
		t.Fatalf("RecycleList: %v", err)
	}
	if len(list) != 2 || list[0].Name != "old.iso" || list[0].Path != "/backup/iso" {
		t.Fatalf("回收站解析不对: %+v", list)
	}
	if !list[1].IsDir {
		t.Errorf("目录标记丢了: %+v", list[1])
	}

	bms, _, err := c.BookmarkList(ctx, "", 20)
	if err != nil || len(bms) != 1 || bms[0].ID != "B1" {
		t.Fatalf("收藏解析不对: %v %+v", err, bms)
	}

	res, total, err := c.Search(ctx, "win", 50)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if total != 2 || len(res) != 2 {
		t.Fatalf("搜索结果不对: total=%d len=%d", total, len(res))
	}
	if res[0].Name != "win11.iso" || res[0].Size != 6442450944 {
		t.Errorf("搜索条目字段不对: %+v", res[0])
	}
	if res[0].Path != "/backup" || res[1].Path != "/iso/old" {
		t.Errorf("搜索路径不对: %q %q", res[0].Path, res[1].Path)
	}

	// 请求体字段：pageInfo.pageCursor/pageSize、conditions.keyword
	if _, ok := seen["recycle"]["pageInfo"].(map[string]any); !ok {
		t.Errorf("回收站请求体缺 pageInfo: %v", seen["recycle"])
	}
	cond, _ := seen["search"]["conditions"].(map[string]any)
	if cond["keyword"] != "win" {
		t.Errorf("搜索请求体 keyword 不对: %v", seen["search"])
	}

	if err := c.RecycleRestore(ctx, []string{"R1"}); err != nil {
		t.Errorf("RecycleRestore: %v", err)
	}
	if ids, _ := seen["restore"]["fileIds"].([]any); len(ids) != 1 || ids[0] != "R1" {
		t.Errorf("恢复请求体不对: %v", seen["restore"])
	}
	if err := c.BookmarkSet(ctx, []string{"B1"}, false); err != nil {
		t.Errorf("BookmarkSet: %v", err)
	}
	if _, hit := seen["bookmarkDel"]; !hit {
		t.Errorf("取消收藏打错了接口")
	}
	if err := c.RecycleClear(ctx); err != nil {
		t.Errorf("RecycleClear: %v", err)
	}
	if !strings.Contains(strings.ToLower(srv.URL), "127.0.0.1") {
		t.Logf("server=%s", srv.URL)
	}
}
