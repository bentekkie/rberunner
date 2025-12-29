package outputs

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

type RepoRef struct {
	Type           string `json:"type"`
	Name           string `json:"name"`
	Ref            string `json:"ref"`
	RepositoryType string `json:"repositoryType"`
}

type Input struct {
	Key   *InputEntry `json:"key"`
	Value *InputEntry `json:"value"`
}

func (token *InputEntry) UnmarshalJSON(data []byte) error {
	if json.Unmarshal(data, &token.Bool) == nil {
		token.Type = 5
		return nil
	} else if json.Unmarshal(data, &token.Num) == nil {
		token.Bool = nil
		token.Type = 6
		return nil
	} else if json.Unmarshal(data, &token.Lit) == nil {
		token.Bool = nil
		token.Num = nil
		token.Type = 0
		return nil
	} else {
		token.Bool = nil
		token.Num = nil
		token.Lit = nil
		type InputEntry2 InputEntry
		return json.Unmarshal(data, (*InputEntry2)(token))
	}
}

type InputEntry struct {
	Type int     `json:"type"`
	File int     `json:"file"`
	Line int     `json:"line"`
	Col  int     `json:"col"`
	Lit  *string `json:"lit"`
	Bool *bool   `json:"bool"`
	Num  *int    `json:"num"`
}

type Inputs struct {
	Type int     `json:"type"`
	File int     `json:"file"`
	Line int     `json:"line"`
	Col  int     `json:"col"`
	Map  []Input `json:"map"`
}

type JobStep struct {
	Type      string  `json:"type"`
	Reference RepoRef `json:"reference"`
	Inputs    Inputs  `json:"inputs"`
}

type JobConfig struct {
	Steps []JobStep `json:"steps"`
}

func UTF16BytesToString(b []byte, o binary.ByteOrder) string {
	utf := make([]uint16, (len(b)+(2-1))/2)
	for i := 0; i+(2-1) < len(b); i += 2 {
		utf[i/2] = o.Uint16(b[i:])
	}
	if len(b)/2 < len(utf) {
		utf[len(utf)-1] = utf8.RuneError
	}
	return string(utf16.Decode(utf))
}

func utf16ToUTF8(b []byte) ([]byte, error) {
	r := transform.NewReader(bytes.NewReader(b), unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM).NewDecoder())
	var out bytes.Buffer
	w := transform.NewWriter(&out, unicode.UTF8.NewEncoder())
	_, err := io.Copy(w, r)
	return out.Bytes(), err
}

func Find(rawJson []byte) ([]string, error) {
	var outputs []string
	var cfg JobConfig

	rawJson, err := utf16ToUTF8(rawJson)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(rawJson, &cfg); err != nil {
		return nil, err
	}
	for _, step := range cfg.Steps {
		if step.Type != "action" {
			continue
		}
		if step.Reference.RepositoryType != "GitHub" {
			continue
		}
		if step.Reference.Name != "bentekkie/actions-rbe-output" {
			continue
		}
		for _, input := range step.Inputs.Map {
			if input.Key.Lit == nil || *input.Key.Lit != "name" {
				continue
			}
			if input.Value.Lit == nil {
				continue
			}
			outputs = append(outputs, "actions_outputs/"+*input.Value.Lit)
		}
	}
	return outputs, nil
}
