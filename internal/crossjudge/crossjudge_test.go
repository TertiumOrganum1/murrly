package crossjudge

import "testing"

func TestLatinPreservedBeatsCyrillicized(t *testing.T) {
	good := "Поднял RabbitMQ и Kafka, всё работает."
	bad := "Поднял реббит мкью и кафко, всё работает."
	if !Better(good, bad) {
		t.Fatalf("Latin-preserving (%.2f) should beat Cyrillicized (%.2f)", Score(good, bad), Score(bad, good))
	}
}

func TestPunctuatedCapitalisedBeatsBare(t *testing.T) {
	good := "Короче, смотри, это работает. Дальше проверим."
	bare := "короче смотри это работает дальше проверим"
	if !Better(good, bare) {
		t.Fatalf("clean (%.2f) should beat bare (%.2f)", Score(good, bare), Score(bare, good))
	}
}

func TestStutterPenalised(t *testing.T) {
	clean := "Дежурный инженер идёт смотреть логи."
	stutter := "Идём идём идём смотреть смотреть логи."
	if Score(stutter, clean) >= Score(clean, stutter) {
		t.Fatalf("stutter should score below clean")
	}
}

func TestMuchShorterPenalised(t *testing.T) {
	full := "Слушай, надо проверить весь список терминов в документе."
	truncated := "Слушай."
	if Better(truncated, full) {
		t.Fatalf("truncated should not beat the full candidate")
	}
}

func TestSpeakerTagHallucinationLosesToClean(t *testing.T) {
	clean := "Так, а можешь себе как-то записать скилл для формирования вот таких опросников?"
	halluc := "Михаил Барбардов, JR.: Так, а можешь себе как-то записать скилл для формирования вот таких опросников?"
	if Score(halluc, clean) >= Score(clean, halluc) {
		t.Fatalf("speaker-tag hallucination (%.2f) must score below clean (%.2f)", Score(halluc, clean), Score(clean, halluc))
	}
}

func TestGuillemetDialogueHallucinationLosesToClean(t *testing.T) {
	clean := "Я первоначально ее взял для смешанного русского с техническими терминами. Она очень много лажает."
	halluc := "Я первоначально ее взял для смешанного русского с техническими терминами. «А что-то у нас есть?» Она очень много лажает."
	if Score(halluc, clean) >= Score(clean, halluc) {
		t.Fatalf("guillemet hallucination (%.2f) must score below clean (%.2f)", Score(halluc, clean), Score(clean, halluc))
	}
}
