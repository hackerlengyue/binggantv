package feedback

import "testing"

func TestModalSpeaksChinese(t *testing.T) {
	a := newModalApp(true)
	tt := modalTester(t, a, ModalProps{Title: "Delete files"})
	tt.SetLocale("zh-Hans")
	settle(tt)
	for _, text := range []string{"确定", "取消"} {
		if !tt.HasText(text) {
			t.Errorf("no %q in %q", text, tt.Texts())
		}
	}
}
