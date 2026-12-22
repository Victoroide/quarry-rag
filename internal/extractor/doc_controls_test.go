package extractor

import "testing"

func docControlMark(mark string, more ...byte) docRun {
	return docRun{text: mark, modifiers: append([]byte{0x55, 0x08, 1}, more...)}
}

func TestDOCContentControlMarksAreNotText(t *testing.T) {
	r, mark := docText, docControlMark
	checkDOCScriptRows(t, []docScriptRow{
		{"form answer", []docRun{r("Answer: "), mark("<"), r("I accept the terms of delivery"), mark(">"), r(" (signed).")}, "Answer: I accept the terms of delivery (signed)."},
		{"element name", []docRun{r("He holds "), mark("<"), r("a valid passport"), mark(">"), r(".")}, "He holds a valid passport."},
		{"other text", []docRun{r("Name: "), mark("<"), r("Ana Lopez"), mark(">")}, "Name: Ana Lopez"},
		{"sixteen-bit text", []docRun{r("Name: "), docWide(mark("<")), docWide(r("世界")), docWide(mark(">"))}, "Name: 世界"},
		{"neighboring marks", []docRun{mark("<<"), r("a"), mark("><"), r("b"), mark(">>")}, "ab"},
		{"typed comparison", []docRun{r("x < y and y > z")}, "x < y and y > z"},
		{"typed text with the property off", []docRun{r("x "), {text: "<", modifiers: []byte{0x55, 0x08, 0}}, r(" y")}, "x < y"},
		{"typed inside a control", []docRun{mark("<"), r("x < y"), mark(">")}, "x < y"},
		{"other special character", []docRun{r("a"), mark("="), r("b")}, "a=b"},
		{"table cell", []docRun{r("Accepted\x07"), mark("<"), r("I accept"), mark(">"), r("\x07\x07End")}, "Accepted\tI accept\t\tEnd"},
		{"over two paragraphs", []docRun{mark("<"), r("one\rtwo"), mark(">"), r("\rthree")}, "one\n\ntwo\n\nthree"},
		{"tracked deletion", []docRun{r("a "), mark("<", 0x00, 0x08, 1), docDeleted("gone"), mark(">", 0x00, 0x08, 1), r("b")}, "a b"},
		{"deleted text in a control", []docRun{r("a "), mark("<"), docDeleted("10"), r("20"), mark(">"), r(" b")}, "a 20 b"},
		{"raised digits", []docRun{r("10"), mark("<"), docSup("2"), mark(">"), r(" m")}, "10^2 m"},
	})
}
