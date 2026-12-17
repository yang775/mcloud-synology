package api

import "testing"

func TestExtractItemsCutoverShape(t *testing.T) {
	out := map[string]any{
		"code": "0000",
		"data": map[string]any{
			"data": map[string]any{
				"items": []any{
					map[string]any{"fileId": "Fq1", "name": "backup", "type": "folder"},
					map[string]any{"fileId": "Fq2", "name": "a.txt", "type": "file", "size": float64(12)},
				},
				"nextPageCursor": "",
			},
		},
	}
	items := extractItems(out)
	if len(items) != 2 {
		t.Fatalf("items=%d", len(items))
	}
	e := parseEntry(items[0].(map[string]any))
	if e.ID != "Fq1" || e.Name != "backup" || !e.IsDir {
		t.Errorf("entry=%+v", e)
	}
	e2 := parseEntry(items[1].(map[string]any))
	if e2.IsDir || e2.Size != 12 {
		t.Errorf("entry2=%+v", e2)
	}
}
