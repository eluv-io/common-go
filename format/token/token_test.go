package token_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eluv-io/common-go/format/codecs"
	"github.com/eluv-io/common-go/format/encryption"
	"github.com/eluv-io/common-go/format/id"
	"github.com/eluv-io/common-go/format/token"
	"github.com/eluv-io/utc-go"
)

var (
	qid          = id.MustParse("iq__99d4kp14eSDEP7HWfjU4W6qmqDw")
	nid          = id.MustParse("inod3Sa5p3czRyYi8GnVGnh8gBDLaqJr")
	allocationID = id.MustParse("illc2KRn6vRvn8U3gczhSMJwd1")

	qwt = func() *token.Token {
		t, _ := token.NewObject(token.QWrite, qid, nid, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
		return t
	}()
	qpwt = func() *token.Token {
		t, _ := token.NewPart(token.QPartWrite, encryption.ClientGen, token.PreambleQPWFlag, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
		return t
	}()
	lrot = func() *token.Token {
		t, _ := token.NewLRO(token.LRO, nid, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
		return t
	}()
	jobt = func() *token.Token {
		t, _ := token.NewJob(nid, allocationID, 0)
		return t
	}()
	zerot = &token.Token{}
)

const expTokenString = "tqw__8UmhDD9cZah58THfAYPf3Shj9hVzfwT51Cf4ZHKpayajzZRyMwCPiSpfS5yqRZfjkDjrtXuRmDa"

func TestBackwardsCompatibilityHack(t *testing.T) {
	tok, err := token.Parse("tq__8UmhDD9cZah58THfAYPf3Shj9hVzfwT51Cf4ZHKpayajzZRyMwCPiSpfS5yqRZfjkDjrtXuRmDa")
	require.NoError(t, err)

	tokBackwardsCompat, err := token.Parse("tqw__8UmhDD9cZah58THfAYPf3Shj9hVzfwT51Cf4ZHKpayajzZRyMwCPiSpfS5yqRZfjkDjrtXuRmDa")
	require.NoError(t, err)

	require.True(t, tok.Equal(tokBackwardsCompat))
}

func TestConversion(t *testing.T) {
	testConversion(t, qwt, token.QWrite, "tqw__")
	testConversion(t, token.Generate(token.QWriteV1), token.QWriteV1, "tqw_")
	testConversion(t, qpwt, token.QPartWrite, "tqp_")
	testConversion(t, token.Generate(token.QPartWriteV1), token.QPartWriteV1, "tqpw")
	testConversion(t, lrot, token.LRO, "tlro")
	testConversion(t, jobt, token.Job, "tjob")
	testConversion(t, token.Generate(token.Command), token.Command, "tcmd")
	testConversion(t, token.Generate(token.QRead), token.QRead, "tqr_")
}

func TestQRead(t *testing.T) {
	nid2 := id.MustParse("inod2pH7Fr4cjH2tgvvf7bGsjBiWkkHn")
	bts := bytes.Repeat([]byte{7}, 33)
	tok, err := token.NewQRead(qid, []id.ID{nid, nid2}, bts)
	require.NoError(t, err)
	require.True(t, tok.NIDs[0].Equal(nid))
	require.Len(t, tok.NIDs, 2)
	require.True(t, tok.NIDs[1].Equal(nid2))

	decoded, err := token.QRead.FromString(tok.String())
	require.NoError(t, err)
	require.True(t, tok.Equal(decoded))
	require.True(t, decoded.QID.Equal(qid))
	require.Equal(t, bts, decoded.Bytes)
	require.Len(t, decoded.NIDs, 2)
	require.True(t, decoded.NIDs[1].Equal(nid2))

	// one node only
	single, err := token.NewQRead(qid, []id.ID{nid}, bts)
	require.NoError(t, err)
	decoded, err = token.Parse(single.String())
	require.NoError(t, err)
	require.Len(t, decoded.NIDs, 1)
	require.False(t, single.Equal(tok))

	_, err = token.NewQRead(qid, nil, bts)
	require.Error(t, err)
	_, err = token.NewQRead(qid, []id.ID{qid}, bts)
	require.Error(t, err)
	_, err = token.NewQRead(nid, []id.ID{nid}, bts)
	require.Error(t, err)
	_, err = token.NewQRead(qid, []id.ID{nid}, nil)
	require.Error(t, err)

	// read tokens of the same content and nodes differ at their end, where the random bytes are
	other, err := token.NewQRead(qid, []id.ID{nid, nid2}, bytes.Repeat([]byte{8}, 33))
	require.NoError(t, err)
	require.NotEqual(t, tok.String()[len(tok.String())-8:], other.String()[len(other.String())-8:])

	// a write token's encoding is not a valid read token
	w, err := token.NewObject(token.QWrite, qid, nid, bts...)
	require.NoError(t, err)
	_, err = token.Parse("tqr_" + w.String()[5:])
	require.Error(t, err)
}

func TestCommand(t *testing.T) {
	created := utc.MustParse("2025-11-19T12:01:02.345Z")
	tok, err := token.NewCommand(nid, created)
	require.NoError(t, err)
	require.Equal(t, created, tok.Created())
	require.True(t, tok.NID.Equal(nid))

	other, err := token.NewCommand(nid, created)
	require.NoError(t, err)
	require.False(t, tok.Equal(other), "random bytes must differ")

	decoded, err := token.Command.FromString(tok.String())
	require.NoError(t, err)
	require.Equal(t, created, decoded.Created())
	require.True(t, decoded.NID.Equal(nid))

	require.Equal(t, utc.Zero, lrot.Created())

	_, err = token.NewCommand(id.Generate(id.Q), created)
	require.Error(t, err)
	_, err = token.NewCommand(nid, utc.Zero)
	require.Error(t, err)

	// a command token with bytes of the wrong length is refused
	short, err := token.NewLRO(token.LRO, nid, 1, 2, 3)
	require.NoError(t, err)
	_, err = token.Parse("tcmd" + short.String()[4:])
	require.Error(t, err)
}

func testConversion(t *testing.T, tok *token.Token, code token.Code, prefix string) {
	fmt.Println(tok.String())

	err := tok.AssertCode(code)
	require.NoError(t, err)

	encoded := tok.String()
	assert.Equal(t, prefix, encoded[:len(prefix)])

	decoded, err := token.FromString(encoded)
	assert.NoError(t, err)
	err = decoded.AssertCode(code)
	require.NoError(t, err)

	assert.Equal(t, tok.String(), decoded.String())
	assert.True(t, tok.Equal(decoded))

	assert.Equal(t, encoded, fmt.Sprint(tok))
	assert.Equal(t, encoded, fmt.Sprintf("%v", tok))
	assert.Equal(t, "blub"+encoded, fmt.Sprintf("blub%s", tok))
}

func TestNil(t *testing.T) {
	tok := (*token.Token)(nil)
	require.Nil(t, tok)
	require.True(t, tok.IsNil())
	require.False(t, tok.IsValid())
	require.True(t, tok.Equal(nil))
	require.Contains(t, tok.AssertCode(token.QWrite).Error(), "token is nil")
	require.Equal(t, "nil", tok.Describe())
	require.Contains(t, tok.Validate().Error(), "token is nil")

	bts, err := json.Marshal(tok)
	require.NoError(t, err)
	require.Equal(t, `null`, string(bts))
	tokWrapper := struct {
		Token *token.Token `json:"token"`
	}{}
	err = json.Unmarshal([]byte(`{"token":null}`), &tokWrapper)
	require.NoError(t, err)
	require.True(t, tokWrapper.Token.IsNil())

	buf := bytes.NewBuffer(nil)
	err = codecs.CborV2MuxCodec.Encoder(buf).Encode(tokWrapper)
	require.NoError(t, err)
	err = codecs.CborV2MuxCodec.Decoder(buf).Decode(&tokWrapper)
	require.NoError(t, err)
	require.True(t, tokWrapper.Token.IsNil())
}

func TestZero(t *testing.T) {
	require.NotNil(t, zerot)
	require.NotZero(t, zerot)
	require.Error(t, zerot.Validate())
}

func TestInvalidStringConversions(t *testing.T) {
	tests := []struct {
		tok string
	}{
		{tok: "blub"},
		{tok: "tqw_"},
		{tok: "qwt_00001111"},
		{tok: "tqw "},
		{tok: "tqw_1W7LcTy70"},
		{tok: "tq__xevbBFoiALJxdwZdxpR5XBvfqvTaDxf7"},  // a tqw_ with the w removed...
		{tok: "tqw__xevbBFoiALJxdwZdxpR5XBvfqvTaDxf7"}, // a new QWrite with invalid data
	}
	for _, test := range tests {
		t.Run(test.tok, func(t *testing.T) {
			tok, err := token.FromString(test.tok)
			assert.Error(t, err)
			assert.Nil(t, tok)
			fmt.Println(err)
		})
	}
}

func TestInvalidStringConversions2(t *testing.T) {
	tests := []struct {
		tok string
	}{
		{tok: ""},
		{tok: "blub"},
		{tok: "qwt_"},
		{tok: "qwt_00001111"},
		{tok: "qwt "},
		{tok: "tqw_1W7LcTy70"},
		{tok: token.Generate(token.QPartWrite).String()},
	}
	for _, test := range tests {
		t.Run(test.tok, func(t *testing.T) {
			tok, err := token.QWriteV1.FromString(test.tok)
			assert.Error(t, err)
			assert.Nil(t, tok)
		})
	}
}

func TestJSON(t *testing.T) {
	for _, val := range []any{qwt, *qwt} {
		t.Run(fmt.Sprintf("%T", val), func(t *testing.T) {
			b, err := json.Marshal(val)
			assert.NoError(t, err)
			assert.Equal(t, "\""+expTokenString+"\"", string(b))

			var unmarshalled token.Token
			err = json.Unmarshal(b, &unmarshalled)
			assert.NoError(t, err)
			assert.True(t, qwt.Equal(&unmarshalled))
			assert.Equal(t, qwt.String(), unmarshalled.String())
		})
	}
}

type Wrapper struct {
	Token *token.Token
}

func TestWrappedJSON(t *testing.T) {
	s := Wrapper{
		Token: qwt,
	}
	b, err := json.Marshal(s)
	assert.NoError(t, err)
	assert.Contains(t, string(b), expTokenString)

	fmt.Println(string(b))

	var unmarshalled Wrapper
	err = json.Unmarshal(b, &unmarshalled)
	assert.NoError(t, err)
	assert.True(t, s.Token.Equal(unmarshalled.Token))
}

func TestNewLocalFile(t *testing.T) {
	validate := func(tok *token.Token) {
		require.NoError(t, tok.AssertCode(token.LocalFile))
		require.Equal(t, nid, tok.NID)
		require.Equal(t, qid, tok.QID)
	}

	tok, err := token.NewLocalFile(nid, qid, []byte("some bytes"))
	require.NoError(t, err)
	fmt.Println(tok)
	validate(tok)

	tok2, err := token.Parse(tok.String())
	require.NoError(t, err)
	validate(tok2)

	validateError := func(tok *token.Token, err error) {
		require.Nil(t, tok)
		require.Error(t, err)
	}
	validateError(token.NewLocalFile(nid, qid, nil))
	validateError(token.NewLocalFile(nid, qid, []byte{}))
	validateError(token.NewLocalFile(nil, qid, []byte{1}))
	validateError(token.NewLocalFile(nid, nil, []byte{1}))
}

func ExampleToken_Describe_object() {
	tok, _ := token.FromString("tq__3WhUFGKoJAzvqrDWiZtkcfQHiKp4Gda4KkiwuRgX6BTFfq7hNeji2hPDW6qZxLuk7xAju4bgm8iLwK")
	fmt.Println(tok.Describe())

	// Output:
	//
	// type:   content write token
	// bytes:  0xe6ded2a798ac1f820fe871c6170b6d12
	// qid:    iq__1Bhh3pU9gLXZiNDL6PEZuEP5ri
	// nid:    inod2KRn6vRvn8U3gczhSMJwd1
}

func ExampleToken_Describe_part() {
	tok, _ := token.FromString("tqp_NHG92YAkoUg7dnCrWT8J3RLp6")
	fmt.Println(tok.Describe())

	// Output:
	//
	// type:   content part write token
	// bytes:  0x5b28b6f7c5410bff09967db0e7e1a997
	// scheme: cgck
	// flags:  [preamble]
}

func ExampleToken_Describe_lro() {
	tok, _ := token.FromString("tlro12hb4zikV2ArEoXXyUV6xKJPfC6Ff2siNKDKBVM6js8adif81")
	fmt.Println(tok.Describe())

	// Output:
	//
	// type:   bitcode LRO handle
	// bytes:  0x2df2a5d3d6c4e0830a95e7f1e8c779f6
	// nid:    inod2KRn6vRvn8U3gczhSMJwd1
}

func ExampleToken_Describe_localFile() {
	tok, _ := token.FromString("tlf_HSQJP67VzgDtDSwhGoSTog7XxkePrBfLagrm8p7QWUqUPiuoj1gp5MvrxS3awRCZu6oMQdNZPUWxM8b9uan")
	fmt.Println(tok.Describe())

	// Output:
	//
	// type:   local file
	// bytes:  0x9cd9260a25a7013e0e9a48f7a83a5937
	// qid:    iq__99d4kp14eSDEP7HWfjU4W6qmqDw
	// nid:    inod3Sa5p3czRyYi8GnVGnh8gBDLaqJr
}

func ExampleToken_Describe_command() {
	tok := &token.Token{
		Code:  token.Command,
		NID:   nid,
		Bytes: []byte{0, 0, 1, 0x9a, 0x9e, 0x2b, 0x5c, 0x7b, 1, 2, 3, 4, 5, 6, 7, 8},
	}
	tok.MakeString()
	tok, _ = token.FromString(tok.String())
	fmt.Println(tok.Describe())

	// Output:
	//
	// type:   command
	// bytes:  0x0000019a9e2b5c7b0102030405060708
	// nid:    inod3Sa5p3czRyYi8GnVGnh8gBDLaqJr
	// time:   2025-11-19T22:10:33.211Z
}

func ExampleToken_Describe_job() {
	tok, _ := token.FromString("tjobHXBC55Jkr5oz6Eg7LGYUkRgZGygNkjDVBstCGzY1GvJ3i5tsrQTY5ad6w")
	fmt.Println(tok.Describe())

	// Output:
	//
	// type:   allocated job
	// bytes:  0x30
	// alloc:  illc2KRn6vRvn8U3gczhSMJwd1
	// nid:    inod3Sa5p3czRyYi8GnVGnh8gBDLaqJr
}
