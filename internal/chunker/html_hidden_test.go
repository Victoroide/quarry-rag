package chunker

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPageLeavesOutHiddenControls(t *testing.T) {
	for _, opening := range []string{
		"<nav hidden>", "<menu hidden>", "<dialog>", "<search hidden>", "<button hidden>", "<output hidden>", "<select hidden>", "<textarea hidden>",
		"<div role=navigation hidden>", "<ul role=menu hidden>", "<ul role=menubar hidden>", "<div role=dialog hidden>", "<div role=alertdialog hidden>",
		"<div role=search hidden>", "<div role=status hidden>", "<div role=ALERT style='display:none'>", "<div role=' dialog document' hidden>",
		"<template>", "<noscript>",
	} {
		name := strings.FieldsFunc(opening, func(r rune) bool { return strings.ContainsRune("< >", r) })[0]
		text := chunkText(t, "<!DOCTYPE html><p>Hours</p>"+opening+"secret</"+name+"><p>end</p>")
		assert.Equal(t, "<!DOCTYPE html>\n\nHours\n\nend", text, opening)
	}
	for _, opening := range []string{"<nav>", "<dialog open>", "<div role=menu>", "<button>", "<div role=alert>"} {
		name := strings.FieldsFunc(opening, func(r rune) bool { return strings.ContainsRune("< >", r) })[0]
		text := chunkText(t, "<!DOCTYPE html><p>Hours</p>"+opening+"<b>seen <i hidden>secret</i></b></"+name+">")
		assert.Equal(t, "<!DOCTYPE html>\n\nHours\n\nseen", text, opening)
	}
}

func TestPageKeepsOtherHiddenText(t *testing.T) {
	testShown(t, "<!DOCTYPE html><p>Hours</p>", []shownCase{
		{"plain element", "<div hidden>seen</div>", "Hours\n\nseen"},
		{"style", "<div style='display:none'>seen</div>", "Hours\n\nseen"},
		{"tab", "<div role=tabpanel hidden>seen</div>", "Hours\n\nseen"},
		{"accordion", "<h3><button>When?</button></h3><div role=region hidden>At noon</div>", "Hours\n\nWhen?\n\nAt noon"},
		{"tooltip", "<span role=tooltip hidden>seen</span><p popover>seen</p>", "Hours\n\nseen\n\nseen"},
		{"answer in a card that opens on a click", "<div role=button aria-expanded=false>seen<div hidden>seen</div></div>", "Hours\n\nseen\n\nseen"},
		{"step of a form", "<form hidden><fieldset hidden><label hidden>seen</label></fieldset></form>", "Hours\n\nseen"},
		{"whole page", "<body style='display:none'><main hidden>seen</main></body>", "Hours\n\nseen"},
		{"found or opened by the reader", "<nav><p hidden=until-found>seen</p><details><summary>More</summary>seen</details></nav>", "Hours\n\nseen\n\nMore\n\nseen"},
		{"role instead of the element", "<nav role=tabpanel hidden>seen</nav><menu role=list hidden>seen</menu><button role=tab><b hidden>seen</b></button>", "Hours\n\nseen\n\nseen\n\nseen"},
		{"content in a control", "<nav><div role=tabpanel hidden>seen <b hidden>seen</b></div></nav><dialog open><article hidden>seen</article></dialog>", "Hours\n\nseen seen\n\nseen"},
		{"other content in a control", "<nav><section role=region hidden>seen</section><main hidden>seen</main></nav>", "Hours\n\nseen\n\nseen"},
		{"equation shown as a picture", "<span style='display:none'><math><mi>E</mi></math></span><img src=e.svg>", "Hours\n\nE"},
		{"control without an end", "<nav><p hidden>seen</p><p>seen</p>", "Hours\n\nseen\n\nseen"},
		{"page for browsers without scripts", "<noscript><h1>seen</h1><p hidden>seen</p></noscript>", "Hours\n\nseen\n\nseen"},
		{"template of a shadow tree", "<template shadowrootmode=open><b hidden>seen</b></template>", "Hours\n\nseen"},
	})
}

func TestHidingIsReadAsInABrowser(t *testing.T) {
	cases := []shownCase{
		{"any value of hidden", "<div hidden=false>secret</div>", ""},
		{"display", "<div style='color:red; DISPLAY : None'>secret</div>", ""},
		{"entity in a style", "<div style='display&colon;none'>secret</div>", ""},
		{"visibility", "<div style='visibility:hidden'>secret <b>secret</b></div>", ""},
		{"visible in a hidden element", "<div style='visibility:hidden'><p style='visibility:visible'>seen</p></div>", "seen"},
		{"important declaration", "<div style='display:none ! important;display:block'>secret</div>", ""},
		{"unknown value", "<div style='display:none;display:nothing'>secret</div>", ""},
		{"nested", "<div hidden>secret<div hidden>secret</div>secret</div>seen", "seen"},
		{"rows and cells", "<table><tr hidden><td>secret</td></tr><tr><td>seen</td><td hidden>secret</td></tr></table>", "seen"},
		{"invisible cell", "<table><tr><td>a</td><td style='visibility:hidden'>secret</td><td>b</td></tr></table>", "a | b"},
		{"link in an object in a link", "<a hidden>secret<object><a>secret</a></object></a>", ""},
		{"control without an end in another", "<div role=menu><b hidden>secret</b>seen", "seen"},
		{"noscript with other end tags", "<div><noscript></p></div>secret</noscript></div>", ""},
		{"heading with another end tag", "<h2 hidden>secret</h3><p>seen</p><h3>seen</h2>", "seen\n\nseen"},
		{"last declaration", "<div style='display:none;display:block'>seen</div>", "seen"},
		{"style before the attribute", "<div hidden style='display:flex'>seen</div>", "seen"},
		{"another property", "<div style='overflow:hidden;--display:none'>seen</div>", "seen"},
		{"none in quotes", "<div style=\"font-family:'a;display:none;b'\">seen</div>", "seen"},
		{"none in parentheses", "<div style='background:url(a;display:none;b)'>seen</div>", "seen"},
		{"none in braces", "<div style='&:hover{color:red;display:none;}'>seen</div>", "seen"},
		{"comment in a style", "<div style='/*;display:none;*/color:red'>seen</div>", "seen"},
		{"comment inside a name", "<div style='disp/**/lay:none'>seen</div>", "seen"},
		{"escaped semicolon", "<div style='font:\\;display:none'>seen</div>", "seen"},
		{"invalid mark after a value", "<div style='display:none!x'>seen</div>", "seen"},
		{"visibility decided elsewhere", "<div style='visibility:hidden;visibility:inherit'>seen</div>", "seen"},
		{"display of the browser", "<div style='display:none;display:revert'>seen</div>", "seen"},
		{"second attribute", "<div style='color:red' style='display:none'>seen</div><div hidden=until-found hidden>seen</div>", "seen\n\nseen"},
		{"code between the attributes", "<div {% if closed %} hidden {% endif %}>seen</div>", "seen"},
		{"hidden for screen readers only", "<b aria-hidden=true>seen</b>", "seen"},
		{"hidden attribute of a drawing", "<svg hidden><text>seen</text></svg>", "seen"},
		{"no end tag", "<b hidden>seen", "seen"},
		{"heading without an end tag", "<h2 hidden>seen<h2>seen</h2><p>seen</p></h2>", "seen\n\nseen\n\nseen"},
		{"link without an end tag", "<a hidden>seen <a>seen</a><p>seen</p></a>", "seen seen\n\nseen"},
		{"button without an end tag", "<button hidden>seen<button>seen</button><p>seen</p></button>", "seen seen\n\nseen"},
		{"paragraph that a block ends", "<p hidden>seen<div>seen</div></p>", "seen\n\nseen"},
		{"item that the next one ends", "<ul><li hidden>seen<li>seen</li></li></ul>", "seen\n\nseen"},
		{"form in a form", "<form hidden>secret<form>secret</form>seen</form>", "seen"},
		{"hidden form in a form", "<form><form hidden>seen</form></form>", "seen"},
		{"form between rows", "<table><tr><form hidden><td>seen</td></form></tr></table>", "seen"},
		{"button with its own role", "<button role=button hidden>secret</button>", ""},
	}
	for i := range cases {
		cases[i].input = "<nav>" + cases[i].input + "</nav>"
		cases[i].want = strings.TrimSpace("Hours\n\n" + cases[i].want)
	}
	testShown(t, "<!DOCTYPE html><p>Hours</p>", cases)
}

func TestHiddenInputLeavesACellEmpty(t *testing.T) {
	testShown(t, "<!DOCTYPE html>", []shownCase{
		{"hidden", "<table><tr><td>a</td><td><input type=hidden value=1></td><td>b</td></tr></table>", "a | b"},
		{"shown", "<table><tr><td>a</td><td><input type=text value=1></td><td>b</td></tr></table>", "a b"},
	})
	const text = "<table><tr><td>a</td><td><input type=hidden></td><td>b</td></tr></table>"
	assert.Equal(t, "a | b", chunkText(t, text))
	assert.Equal(t, "a b", NewChunker(512, 0).ForExtractedText().Chunk("doc", text)[0].Text, "a Word or PDF file about HTML")
}

func TestPageKeepsTextAfterAnUnclosedHiddenElement(t *testing.T) {
	const rest = "<p>Platform 4</p><p>Exit 2</p>"
	for _, opening := range []string{"<nav hidden>", "<nav><b hidden>", "<template>", "<noscript>", "<dialog>", "<div role=dialog hidden>"} {
		for _, page := range []string{
			"<!DOCTYPE html><body><p>Hours</p>" + opening + rest,
			"<!DOCTYPE html><body><p>Hours</p>" + opening + rest + "</body></html>",
			"<!DOCTYPE html><body><section>Hours" + opening + "</section>" + rest,
		} {
			assert.Contains(t, chunkText(t, page), "Platform 4\n\nExit 2", page)
		}
	}
	assert.NotContains(t, chunkText(t, "<!DOCTYPE html><body><p>Hours</p><nav hidden>secret</nav><div><p>cut he"), "secret")
}

func TestTextAboutHTMLKeepsEveryWord(t *testing.T) {
	for _, text := range []string{
		"The <template> element holds markup, and </template> ends it.",
		"<noscript> is shown without scripts and ends with </noscript>",
		"Use <dialog>, then text, then </dialog>.",
		"Write <div hidden>text</div> to hide text.",
		"<div hidden>text</div> hides text.",
		"Write <span style=\"display:none\">text</span> to hide text.",
		"Nest <template> in <b>bold</b> and close it with </template>.",
		"<div hidden={closed}>text</div> <dialog open={shown}>text</dialog>",
		"Example:\n\n    <div hidden>\n      <p>text</p>\n    </div>\n\nThe end",
		"Example:\n<template>\n  <p>text</p>\n</template>\nThe end",
		"<Dialog>\n  text\n</Dialog>\nThe end",
		"~~~html\n<div hidden>text</div>\nwithout the end of the code",
		"<nav hidden>text</nav> <dialog>text</dialog>\n\n<noscript>text</noscript> <template>text</template>",
		"<?xml version=\"1.0\"?>\n<screen>\n<dialog>text</dialog>\n<template>text</template>\n</screen>",
	} {
		assert.Equal(t, strings.Fields(stripTagsOnly(text)), strings.Fields(stripHTML(text)), text)
	}
	for _, text := range []string{
		"Write `<div hidden>text</div>` or `<ol><li>one</li></ol>`.",
		"```html\n<div hidden>text</div>\n<ol start=\"3\"><li>one</li></ol>\n<math><mfrac><mn>1</mn><mn>2</mn></mfrac></math>\n```\n\nThe <b>end</b>",
	} {
		want := strings.NewReplacer("<b>", "", "</b>", "").Replace(text)
		assert.Equal(t, want, stripHTML(text))
	}
	assert.Equal(t, "Use  and  to number items, and  ends them.", strings.ReplaceAll(stripHTML("Use <ol> and <li> to number items, and </ol> ends them."), "\n", ""))
}
