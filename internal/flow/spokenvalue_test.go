// SPDX-License-Identifier: Apache-2.0

package flow

import "testing"

// #198: a value a slot tool records against a line of the transcript. A form
// the comparison does not understand must be unverified, never a contradiction:
// a false one has the bot ask again what the caller has just said clearly.
func TestCompareSpokenValue(t *testing.T) {
	const (
		nothing     = SpokenNothing
		agrees      = SpokenAgrees
		contradicts = SpokenContradicts
		unverified  = SpokenUnverified
	)
	for _, tc := range []struct {
		value, text string
		want        SpokenVerdict
	}{
		// The recorded pairs of the issue.
		{"around 4000", "Around 5000.", contradicts},
		{"around 5000", "Around five thousand.", agrees},
		{"around 5000", "around five thousand.", agrees},
		{"last week", "Maybe next week.", contradicts},
		{"around four thousand", "Around the four thousand.", agrees},
		// Garbled: nothing to compare with.
		{"around four thousand", "around the fountain.", nothing},
		{"four thousand", "for thunder.", nothing},
		{"around four thousand", "for something.", nothing},
		{"五千", "", nothing},
		{"五千", "   ", nothing},
		{"五千", "#あ 按摩 ええ", nothing},

		// The same value however it is written.
		{"5000", "五千", agrees},
		{"五千", "five thousand", agrees},
		{"大概5000块钱", "五千块左右吧。", agrees},
		{"5,000", "5k", agrees},
		{"1,234,567", "1234567", agrees},
		{"5000", "5 千", agrees},
		{"5000", "５０００", agrees},
		{"4500", "four and a half thousand", agrees},
		{"4500", "forty five hundred", agrees},
		{"4500", "four thousand five hundred", agrees},
		{"150", "one hundred and fifty", agrees},
		{"1000", "a thousand", agrees},
		{"1500", "一千五", agrees},
		{"1500", "一千五百", agrees},
		{"15000", "一万五", agrees},
		{"15000", "1万5", agrees},
		{"15000", "1.5万", agrees},
		{"1005", "一千零五", agrees},
		{"十五万", "150000", agrees},
		{"五千", "五千多", agrees},
		{"10086001", "一零零八六零零一", agrees},
		{"1001", "one zero zero one", agrees},

		// Numbers that sound or look close.
		{"四千", "十四", contradicts},
		{"四千", "四十", contradicts},
		{"十四", "四十", contradicts},
		{"一千五", "一万五", contradicts},
		{"一万五", "一千五。", contradicts},
		{"4,000", "14,000", contradicts},
		{"4,000", "40,000", contradicts},
		{"4,000", "5，000", contradicts},
		{"15", "50", contradicts},
		{"fifteen", "fifty", contradicts},
		{"5000", "four and a half thousand", contradicts},

		// Ranges.
		{"两三千", "两三千吧", agrees},
		{"2000到3000", "两三千吧", agrees},
		{"3000-5000", "三到五千", agrees},
		{"四五千", "四千到五千", agrees},
		{"four to five thousand", "Between four and five thousand.", agrees},
		{"4000 to 5000", "between four thousand and five thousand", agrees},
		{"5000", "四五千", unverified},
		{"四千到五千", "四千", unverified},
		{"5000", "四千或者五千", unverified},
		{"8000", "两三千", contradicts},
		{"4-5k", "4 to 5 thousand", agrees},

		// Not understood.
		{"5000", "几千块", unverified},
		{"5000", "十几万", unverified},
		{"5000", "十多万", unverified},
		{"5000", "a couple thousand", unverified},
		{"5000", "half a million", unverified},
		{"5000", "千万别太贵", nothing},
		{"5000", "四千两个人", unverified},
		{"15,000", "fifteen", unverified},
		{"四十万", "四十", unverified},
		{"5000", "five", nothing},
		{"5000", "我要三星的，一个就行", nothing},
		{"5000", "this one, the second one", nothing},
		{"5000", "第二十个问题", nothing},
		{"5000", "十分好", nothing},

		// Corrections name two values: only what follows the last counts.
		{"四千", "五千，不对，四千", agrees},
		{"五千", "五千，不对，四千", contradicts},
		{"4000", "Five, no, four thousand.", agrees},
		{"5000", "five thousand, no, four thousand", contradicts},
		{"5000", "Five thousand, sorry, I mean four thousand.", contradicts},
		{"四千", "不是五千，是四千", agrees},
		{"五千", "不是五千，是四千", contradicts},
		{"五千", "不是五千", nothing},
		{"四千", "五千不是四千", unverified},
		{"五千", "五千不是四千", unverified},
		{"五千", "五千，不对", unverified},
		{"十四号", "四号，不对，十四号", agrees},
		{"四号", "四号，不对，十四号", contradicts},
		{"五千", "五千，对不对？", agrees},
		{"五千", "没错，五千", agrees},
		{"5000", "no more than 5000", agrees},
		{"五千", "五千，四千", unverified},
		{"四千", "五千，四千", agrees},
		{"六千", "五千，四千", unverified},

		// A spoken decimal is one number, with a unit after it.
		{"35000", "三点五万", agrees},
		{"3.5万", "三点五万", agrees},
		{"5万", "三点五万", contradicts},
		{"15000", "一点五万吧", agrees},
		{"125000", "十二点五万", agrees},
		{"32500", "3点25万", agrees},
		{"4500", "four point five thousand", agrees},
		{"4250", "four point two five thousand", agrees},
		{"5000", "four point five thousand", contradicts},
		{"5000", "下午三点，五千块", agrees},
		{"5000", "下午三点五十分", nothing},

		// Dates.
		{"十四号", "四号", contradicts},
		{"14号", "十四号吧", agrees},
		{"4号", "四号", agrees},
		{"the fourteenth", "The 14th.", agrees},
		{"the fourteenth", "the fortieth day", contradicts},
		{"the 21st", "the twenty first", agrees},
		{"October 14", "the fourth", contradicts},
		{"10月14号", "十四号", agrees},
		{"October 14", "Maybe the 14th", agrees},
		{"October 14", "Feb 14", contradicts},
		{"February 14", "Feb. 14", agrees},
		{"May 14", "may 14th", agrees},
		{"12月14号", "十二月十五", contradicts},
		{"12月15号", "十二月十五", agrees},
		{"5000", "十二月五千", agrees},
		{"last week", "next week", contradicts},
		{"下周", "上个星期", contradicts},
		{"下个月", "下个月吧", agrees},
		{"next month", "下个月", agrees},
		{"下个月", "这个月", contradicts},
		{"本周五", "这周五", agrees},
		{"本周五", "周五", agrees},
		{"本周五", "下周五", contradicts},
		{"周四", "星期五", contradicts},
		{"this Friday", "Friday, I think.", agrees},
		{"this Friday", "next Thursday", contradicts},
		{"三个月", "两三个月", unverified},
		{"三个月内", "三个月", agrees},
		{"10月14号", "这周五", unverified},
		{"一周", "一周五天", agrees},
		{"1.5年", "一年半", agrees},
		{"一年", "一年半", contradicts},
		{"三个月", "三个月半", contradicts},

		// Two sorts in one line are each their own.
		{"五千", "五千，下个月买", agrees},
		{"下个月", "五千，下个月买", agrees},
		{"下个月", "五千", nothing},
		{"五千", "下个月", nothing},
		{"5000", "五千，三个月内买", agrees},
		{"五千", "五千三个月内买", unverified},

		// A value with no number is never compared.
		{"high", "Around 5000.", nothing},
		{"再看看", "五千", nothing},
	} {
		if got := CompareSpokenValue(tc.value, tc.text); got != tc.want {
			t.Errorf("CompareSpokenValue(%q, %q) = %v, want %v (value %+v, text %+v)",
				tc.value, tc.text, got, tc.want, readSpoken(tc.value), readSpoken(tc.text))
		}
	}
}

func TestHasSpokenValue(t *testing.T) {
	for value, want := range map[string]bool{
		"五千": true, "around 4000": true, "下个月": true, "Friday": true, "十四号": true,
		"high": false, "再看看": false, "": false, "a new phone": false, "一个": false,
	} {
		if got := HasSpokenValue(value); got != want {
			t.Errorf("HasSpokenValue(%q) = %v, want %v", value, got, want)
		}
	}
}

// Whatever the transcriber writes is read without a panic.
func FuzzCompareSpokenValue(f *testing.F) {
	f.Add("around 4000", "Around 5000.")
	f.Add("一万五", "五千，不对，四千")
	f.Add("5k", "between four and a half and five")
	f.Fuzz(func(_ *testing.T, value, text string) { CompareSpokenValue(value, text) })
}
