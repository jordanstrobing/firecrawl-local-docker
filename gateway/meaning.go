package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// meaning finds text about the same thing in other words. It's loaded from the
// folder in GATEWAY_MODEL, which the image sets. Without it, searches only
// compare words.
var meaning *model

// model is a Model2Vec static embedding model (https://github.com/MinishLab/model2vec).
// It has a vector for each piece of a word, and the sum of a text's vectors says
// what the text is about. There's no neural network to run: thousands of
// passages take a fraction of a second on one CPU core.
type model struct {
	vocabulary map[string]int
	vectors    []byte // little-endian float32s, a row for each entry
	size       int    // of a row, in float32s
}

// loadModel reads a model in the format of Hugging Face from a folder.
func loadModel(folder string) (*model, error) {
	raw, err := os.ReadFile(filepath.Join(folder, "tokenizer.json"))
	if err != nil {
		return nil, err
	}
	var tokenizer struct {
		Model struct {
			Type  string
			Vocab map[string]int
		}
	}
	if err := json.Unmarshal(raw, &tokenizer); err != nil {
		return nil, err
	}

	// A safetensors file is the length of its header, the header and the data.
	if raw, err = os.ReadFile(filepath.Join(folder, "model.safetensors")); err != nil {
		return nil, err
	}
	var header struct {
		Embeddings struct {
			DType string
			Shape [2]int
		}
	}
	if len(raw) < 8 || binary.LittleEndian.Uint64(raw) > uint64(len(raw)-8) {
		return nil, fmt.Errorf("%s: model.safetensors is damaged", folder)
	}
	data := 8 + int(binary.LittleEndian.Uint64(raw))
	if err := json.Unmarshal(raw[8:data], &header); err != nil {
		return nil, err
	}
	m := &model{vocabulary: tokenizer.Model.Vocab, vectors: raw[data:], size: header.Embeddings.Shape[1]}
	if tokenizer.Model.Type != "WordPiece" || header.Embeddings.DType != "F32" ||
		len(m.vocabulary) != header.Embeddings.Shape[0] || len(m.vectors) != 4*m.size*len(m.vocabulary) {
		return nil, fmt.Errorf("%s: not a kind of model this can read", folder)
	}
	return m, nil
}

// vector returns what text is about, with length 1, or zeros if it has no words
// the model knows.
func (m *model) vector(text string) []float32 {
	sum := make([]float32, m.size)
	for _, token := range m.tokens(text) {
		row := m.vectors[4*m.size*token:][:4*m.size]
		for i := range sum {
			sum[i] += math.Float32frombits(binary.LittleEndian.Uint32(row[4*i:]))
		}
	}
	if length := float32(math.Sqrt(similarity(sum, sum))); length > 0 {
		for i := range sum {
			sum[i] /= length
		}
	}
	return sum
}

// similarity is 1 for vectors that mean the same and about 0 for unrelated ones.
func similarity(a, b []float32) float64 {
	var sum float32
	for i := range a {
		sum += a[i] * b[i]
	}
	return float64(sum)
}

// tokens splits text the way the model was trained, which is BERT's: lower case,
// no accents, punctuation apart, and words it doesn't know in the longest pieces
// that it does.
func (m *model) tokens(text string) []int {
	var spaced strings.Builder
	for _, r := range norm.NFD.String(text) {
		switch {
		case unicode.IsSpace(r):
			spaced.WriteByte(' ')
		case r == 0 || r == unicode.ReplacementChar || unicode.In(r, unicode.Mn, unicode.C):
		case unicode.IsPunct(r) || r < unicode.MaxASCII && unicode.IsSymbol(r) || unicode.Is(unicode.Han, r):
			spaced.WriteString(" " + string(r) + " ")
		default:
			spaced.WriteRune(unicode.ToLower(r))
		}
	}
	var found []int
	for word := range strings.FieldsSeq(spaced.String()) {
		found = append(found, m.pieces(word)...)
	}
	return found
}

func (m *model) pieces(word string) []int {
	const longest = 100
	runes := []rune(word)
	if len(runes) > longest {
		return nil
	}
	var found []int
	for start := 0; start < len(runes); {
		prefix := ""
		if start > 0 {
			prefix = "##"
		}
		end := len(runes)
		for ; end > start; end-- {
			if token, ok := m.vocabulary[prefix+string(runes[start:end])]; ok {
				found = append(found, token)
				break
			}
		}
		if end == start {
			return nil
		}
		start = end
	}
	return found
}
