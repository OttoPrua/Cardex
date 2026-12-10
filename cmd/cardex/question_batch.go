package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/OttoPrua/Cardex/internal/loop"
	"github.com/OttoPrua/Cardex/internal/model"
	"github.com/OttoPrua/Cardex/internal/question"
)

const maxAnswerFileBytes = 1 << 20

type batchQuestionAnswer struct {
	ID     string `json:"id"`
	Option string `json:"option"`
}

func questionAnswerFile(home string, asJSON bool, path string, stdout, stderr io.Writer) int {
	answers, err := readQuestionAnswers(path)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	db, err := openStoreForWrite(home)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()
	ctx := context.Background()
	svc := loop.GuardOptionalCompletionAnswers(db, question.New(db, nil))
	saved := make([]model.Question, 0, len(answers))
	for _, answer := range answers {
		q, answerErr := svc.Answer(ctx, answer.ID, answer.Option)
		if answerErr != nil {
			err = fmt.Errorf("question answer %q (%d saved, remaining answers not attempted): %w", answer.ID, len(saved), answerErr)
			break
		}
		saved = append(saved, q)
	}
	if asJSON {
		if code := writeJSON(stdout, saved); code != 0 {
			return code
		}
	} else {
		for _, q := range saved {
			fmt.Fprintf(stdout, "%s\t%s\n", q.ID, q.Answer)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func readQuestionAnswers(path string) ([]batchQuestionAnswer, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxAnswerFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxAnswerFileBytes {
		return nil, fmt.Errorf("question answer file exceeds %d bytes", maxAnswerFileBytes)
	}
	var answers []batchQuestionAnswer
	if err := decodeStrict(raw, &answers); err != nil {
		return nil, fmt.Errorf("question answer file: %w", err)
	}
	if len(answers) == 0 {
		return nil, fmt.Errorf("question answer file must contain a nonempty JSON array")
	}
	seen := make(map[string]bool, len(answers))
	for i, answer := range answers {
		if strings.TrimSpace(answer.ID) == "" || strings.TrimSpace(answer.Option) == "" {
			return nil, fmt.Errorf("question answer entry %d requires id and option", i+1)
		}
		if seen[answer.ID] {
			return nil, fmt.Errorf("question answer file repeats question %q", answer.ID)
		}
		seen[answer.ID] = true
	}
	return answers, nil
}
