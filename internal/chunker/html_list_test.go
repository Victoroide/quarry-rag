package chunker

import "testing"

func TestListItemsKeepTheirNumber(t *testing.T) {
	testShown(t, "<!DOCTYPE html>", []shownCase{
		{"start", "<ol start='3'><li>Third</li><li>Fourth</li></ol>", "3. Third\n\n4. Fourth"},
		{"left out end tags", "<ol><li>a<li>b</ol>", "1. a\n\n2. b"},
		{"value", "<ol><li>a<li value=7>b<li>c</ol>", "1. a\n\n7. b\n\n8. c"},
		{"reversed", "<ol reversed><li>a<ol><li>x<li>y</ol><li>b</ol><ol reversed><li>c</ol>", "2. a\n\n1. x\n\n2. y\n\n1. b\n\n1. c"},
		{"reversed with a start", "<ol reversed start=1><li>a<li>b</ol>", "1. a\n\n0. b"},
		{"letters", "<ol type=a start=26><li>a<li>b</ol><ol type=A><li>c</ol>", "z. a\n\naa. b\n\nA. c"},
		{"Roman numerals", "<ol type=i start=4><li>a</ol><ol type=I start=1994><li>b<li type=1>c</ol>", "iv. a\n\nMCMXCIV. b\n\n1995. c"},
		{"number without a letter", "<ol type=a start=0><li>a<li>b</ol><ol type=I start=4000><li>c</ol>", "0. a\n\na. b\n\n4000. c"},
		{"negative start", "<ol start=-1><li>a<li>b</ol>", "-1. a\n\n0. b"},
		{"invalid numbers", "<ol start=x type=z><li value=99999999999>a<li value='3rd'>b</ol>", "1. a\n\n3. b"},
		{"style", "<ol style='list-style-type:lower-roman'><li>a</ol><ol style='list-style:none'><li>b</ol>", "i. a\n\nb"},
		{"nested", "<ol><li>a<ol type=a><li>b</ol><li>c<ul><li>d</ul></ol><ul><li>e</ul>", "1. a\n\na. b\n\n2. c\n\nd\n\ne"},
		{"nested without own text", "<ol><li><ol type=a><li>b</ol></ol>", "1. a. b"},
		{"items without text", "<ol><li></li><li><img src=a></li><li><p>c</p></li></ol>", "3. c"},
		{"hidden item", "<p>Steps of the day</p><ol><li>a<li hidden>more<li>b</ol>", "Steps of the day\n\n1. a\n\nmore\n\n2. b"},
		{"own numbers", "<ol><li>1. a<li>2) b<li>(3) c<li><b>4.</b> d<li>5: e</ol>", "1. a\n\n2) b\n\n(3) c\n\n4. d\n\n5: e"},
		{"own numbers of two levels", "<ol start=2><li>a<ol><li>2.1 b<li>2.2. c</ol></ol>", "2. a\n\n2.1 b\n\n2.2. c"},
		{"own letters", "<ol type=a><li>a) x<li>b.c</ol>", "a) x\n\nb. b.c"},
		{"first of two attributes", "<ol start=3 start=9><li>a<li value=5 value=8>b</ol>", "3. a\n\n5. b"},
		{"invisible item", "<p>Steps of the day</p><ol><li>a<li style='visibility:hidden'>more<li>b</ol>", "Steps of the day\n\n1. a\n\n2. more\n\n3. b"},
		{"items shown as blocks", "<ol><li>a<li style='display:block'>b<li>c</ol><ol reversed><li>d<li style='display:inline'>e</ol>", "1. a\n\nb\n\n2. c\n\n1. d\n\ne"},
		{"bullets and unknown styles", "<ol style='list-style:inside'><li>a</ol><ol type=A style='list-style-type:inherit'><li>b</ol>", "a\n\nb"},
		{"other own numbers", "<ol><li>3. a<li>4. b</ol><ol><li>3. a<li>b</ol><ol><li>a<li>1. b</ol>", "3. a\n\n4. b\n\n1. 3. a\n\n2. b\n\n1. a\n\n2. 1. b"},
		{"amounts", "<ol><li>1 cup<li>2.5 kg<li>13. May</ol>", "1. 1 cup\n\n2. 2.5 kg\n\n3. 13. May"},
	})
}
