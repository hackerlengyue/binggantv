package i18n

// dict_ux_polish carries the Subtitle Style live-preview samples. The Settings
// preview renders an original line and its translation; the translation sample
// used to be a hardcoded Chinese string. Keeping the samples in one dedicated
// init-time fragment lets the settings page localize that line per UI language
// without editing every wave dictionary, and merge conflicts stay confined
// here. "今晚直播突发新闻" (the source-language sample) is already translated
// by the wave-5 dictionaries; the entries below add the distinct English
// original sample so the English preview can show a genuinely bilingual pair.
func init() {
	mergeInto(dictEn, map[string]string{
		"Breaking news live tonight": "Breaking news live tonight",
	})
	mergeInto(dictZhHant, map[string]string{
		"Breaking news live tonight": "今晚直播突發新聞",
	})
	mergeInto(dictJa, map[string]string{
		"Breaking news live tonight": "今夜のライブ速報ニュース",
	})
	mergeInto(dictDe, map[string]string{
		"Breaking news live tonight": "Eilmeldung heute Abend im Live-TV",
	})
	mergeInto(dictEs, map[string]string{
		"Breaking news live tonight": "Noticias de última hora en directo esta noche",
	})
	mergeInto(dictPt, map[string]string{
		"Breaking news live tonight": "Notícias de última hora ao vivo hoje à noite",
	})
	mergeInto(dictRu, map[string]string{
		"Breaking news live tonight": "Экстренные новости в прямом эфире сегодня вечером",
	})
	mergeInto(dictAr, map[string]string{
		"Breaking news live tonight": "أخبار عاجلة في البث المباشر الليلة",
	})
	mergeInto(dictTh, map[string]string{
		"Breaking news live tonight": "ข่าวด่วนถ่ายทอดสดคืนนี้",
	})
	mergeInto(dictTr, map[string]string{
		"Breaking news live tonight": "Bu akşam canlı yayında son dakika haberleri",
	})
	mergeInto(dictVi, map[string]string{
		"Breaking news live tonight": "Tin nóng trực tiếp tối nay",
	})
}
