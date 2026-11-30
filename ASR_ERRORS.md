# ASR errors against Mediabanken transcripts (2026-11-30)

What our local models get wrong, measured on 21 BCC meeting recordings
(SS26/SC26/BS26 `*_PGM_MU1` plus one `CLN_NOR`) whose human-checked
Mediabanken (MB) transcripts are in MediaBrain. Re-run with
`tools/asr-eval/asr_eval.py` (see its docstring).

## Method

- MediaBrain (`https://brain.lan.bcc.media/query`) holds every model run as a
  revision of the asset's subtitle track; `source` names the model. MB text
  comes in through Vidispine's `Transcribed_Subtitle_SRT` shape;
  `refreshFromVidispine(assetId)` pulls it in when an asset lacks it (19 of the
  21 did).
- MB text is taken as correct, its timing as approximate. MB usually covers
  only the sermon, so each ASR track is cut to MB's time span (±90 s) and
  aligned word by word (lowercase, no punctuation) with `difflib`.
- MB is edited, not verbatim: it drops fillers and false starts and
  occasionally has a passage out of order. Those show up as fillers or as a
  matching long delete/insert pair and are not counted as model errors below.
- BS26_20261018_1100_PGM_MU1 is left out of the totals: its MB text is ~900
  words, too little to score.

## Results (≈92k MB words)

| Model | WER | Biggest issue |
|---|---|---|
| elevenlabs-scribe-v3 | 21.7% | verbatim: keeps fillers MB edits out; transcribes song lyrics |
| nb-whisper-large | 22.4% | drops whole sentences (8.5 pts) |
| whisper-cpp-large-v3 | 23.7% | repetition loops and dropped passages |

whisper-large-v3 is the base model going forward. Its error budget:

| Category | WER pts |
|---|---|
| Dropped passages (≥ 8 words missing) | 5.4 |
| Repetition loops | 4.7 (13 pts in the worst recording) |
| Word substitutions | 5.7 |
| Other short mismatches | 5.8 |
| Long inserts (mostly MB reordering) | 1.3 |
| Fillers / function words (mostly MB editing) | 1.0 |

## Common issues (whisper-large-v3)

1. **Repetition loops.** One sentence repeated for minutes, real speech lost.
   244 loops in 21 recordings, **none in songs**: 138 are in interpreted
   testimonies (Romanian, French, Polish, German, English, Dutch speaker + a
   Norwegian interpreter) where forced `--language no` makes whisper repeat
   its last Norwegian line ("jeg kan ikke så" ×59, "er dere etterlot er" ×55);
   106 are in sermon speech. Fixed by the loop retry in
   `internal/transcriber/whispercpp/loops.go`.
2. **Dropped passages.** Long read-aloud Bible quotes, the first sentences
   of a sermon right after a song (BS26_20261017_1900 0:39:36 came out as
   "Spass huden"), and whatever a loop covered.
3. **Christian and archaic vocabulary.** tjener→tenere, nidkjær→nidskjær,
   kilden→skilden/kjelten, forløper→foreløper, hellig→heldig, trone→troende,
   frukt→frykt, ild/ilden→ill/illen, urokkelig→råkkelig, ugudelige→gudlige,
   bukken→boken, vantro→vanntro, korsfestet→kortsfestet. Several are already
   in `prompts/whisper.txt`; whether the prompt was active for these runs is
   unknown.
4. **Names and Bible books.** Aksel→Axel, Oskar→Oscar, Aslaksen→Arslagsen,
   Abraham→Abram, Josva→Josua, Kristi→kristisk; Korinterne→Korinther(ne),
   Timoteus→Timotheus, Tessalonikerne→Thessalonikerne, Efeserne→feserne.
5. **Homophones.** han→ham (35), de→det (28), og→å (26), har→er (25),
   det→de, er→har, du→det/de/vi, i→de/jeg/vi, der→det.
6. **Danish/Swedish drift.** forlatelse→forladelse, kalt→kaldt, ætt→ett,
   sønns→søns, gudfryktig→gudfrygte, ofret→offret, ytre→yttre,
   ydmyke→ydmygge, lot→låt.
7. **Archaic Bible language modernised.** eder→dere/etter/heder, plural
   "I"→"i", treder frem→trer fram. MB keeps the old translation in quotes.
8. **Compounds.** Split: gudsfrykt→guds frykt (22 incl. inflections),
   idet→i det, såfremt→så fremt, yppersteprest→ypperste prest. Joined:
   kjøds dager→kjødsdager, åpenbarings ånd→åpenbaringsånd, til intet→tilintet.
9. **Word forms and spelling norm.** legemet→legeme (15), frem/fram (22, both
   ways), gudommelig→guddommelig (11), likevel/allikevel, mere/mer, sto/stod.
10. **Numbers and references.** MB writes digits ("Hoseas 7 8"); whisper
    spells them out ("syvende kapittel og åttende vers").
11. **Casing.** Religious terms and proper names lowercased: Ånden (47),
    Hellige (28), Ordet (16), Satan (12), Romerne (16). Sentence-initial
    casing differs because segmentation does.
12. **Songs** are transcribed (MB omits them) but cause no loops.

## Follow-ups

- [x] Loop detection and retry without rolling context (`loops.go`).
- [ ] Per-chunk language detection, or a different strategy, for interpreted
      testimonies.
- [ ] Check VAD at sermon starts after songs.
- [ ] Re-run one recording to see whether the prompt helps; extend it with
      tjener, kilden, forløper, hellig, Aksel, Aslaksen and the Bible book
      spellings.
- [ ] Post-processing: replacement list for Danish/Swedish forms and
      compounds, digits for references, capitals for Ånden/Ordet/Hellige/books.
- [ ] Data quality in MediaBrain: MB tracks are tagged origin `ASR`, kind
      `SUBTITLE`, language `nb`, while ASR tracks are `no`/`TRANSCRIPT`.
