/*
 [The "BSD licence"]
 Copyright (c) 2022 Boris Zhguchev
 All rights reserved.

 Redistribution and use in source and binary forms, with or without
 modification, are permitted provided that the following conditions
 are met:
 1. Redistributions of source code must retain the above copyright
    notice, this list of conditions and the following disclaimer.
 2. Redistributions in binary form must reproduce the above copyright
    notice, this list of conditions and the following disclaimer in the
    documentation and/or other materials provided with the distribution.
 3. The name of the author may not be used to endorse or promote products
    derived from this software without specific prior written permission.

 THIS SOFTWARE IS PROVIDED BY THE AUTHOR ``AS IS'' AND ANY EXPRESS OR
 IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE IMPLIED WARRANTIES
 OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE ARE DISCLAIMED.
 IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR ANY DIRECT, INDIRECT,
 INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT
 NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
 DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
 THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
 (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE OF
 THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
*/

// $antlr-format alignTrailingComments true, columnLimit 150, maxEmptyLinesToKeep 1, reflowComments false, useTab false
// $antlr-format allowShortRulesOnASingleLine true, allowShortBlocksOnASingleLine true, minEmptyLines 0, alignSemicolons ownLine
// $antlr-format alignColons trailing, singleLineOverrulesHangingColon true, alignLexerCommands true, alignLabels true, alignTrailers true

lexer grammar CypherLexer;
channels {
    COMMENTS
}
options {
    caseInsensitive = true;
}

ASSIGN     : '=';
ADD_ASSIGN : '+=';
LE         : '<=';
GE         : '>=';
GT         : '>';
LT         : '<';
NOT_EQUAL  : '<>';
RANGE      : '..';
SEMI       : ';';
DOT        : '.';
COMMA      : ',';
LPAREN     : '(';
RPAREN     : ')';
LBRACE     : '{';
RBRACE     : '}';
LBRACK     : '[';
RBRACK     : ']';
SUB        : '-';
PLUS       : '+';
DIV        : '/';
MOD        : '%';
CARET      : '^';
MULT       : '*';
ESC        : '`';
COLON      : ':';
STICK      : '|';
DOLLAR     : '$';

CALL       : 'CALL';
YIELD      : 'YIELD';
FILTER     : 'FILTER';
EXTRACT    : 'EXTRACT';
COUNT      : 'COUNT';
ANY        : 'ANY';
NONE       : 'NONE';
SINGLE     : 'SINGLE';
ALL        : 'ALL';
ASC        : 'ASC';
ASCENDING  : 'ASCENDING';
BY         : 'BY';
CREATE     : 'CREATE';
DELETE     : 'DELETE';
DESC       : 'DESC';
DESCENDING : 'DESCENDING';
DETACH     : 'DETACH';
EXISTS     : 'EXISTS';
LIMIT      : 'LIMIT';
MATCH      : 'MATCH';
MERGE      : 'MERGE';
ON         : 'ON';
OPTIONAL   : 'OPTIONAL';
ORDER      : 'ORDER';
REMOVE     : 'REMOVE';
RETURN     : 'RETURN';
SET        : 'SET';
SKIP_W     : 'SKIP';
WHERE      : 'WHERE';
WITH       : 'WITH';
UNION      : 'UNION';
UNWIND     : 'UNWIND';
AND        : 'AND';
AS         : 'AS';
CONTAINS   : 'CONTAINS';
DISTINCT   : 'DISTINCT';
ENDS       : 'ENDS';
IN         : 'IN';
IS         : 'IS';
NOT        : 'NOT';
OR         : 'OR';
STARTS     : 'STARTS';
XOR        : 'XOR';
FALSE      : 'FALSE';
TRUE       : 'TRUE';
NULL_W     : 'NULL';
CONSTRAINT : 'CONSTRAINT';
DO         : 'DO';
FOR        : 'FOR';
REQUIRE    : 'REQUIRE';
UNIQUE     : 'UNIQUE';
CASE       : 'CASE';
WHEN       : 'WHEN';
THEN       : 'THEN';
ELSE       : 'ELSE';
END        : 'END';
MANDATORY  : 'MANDATORY';
SCALAR     : 'SCALAR';
OF         : 'OF';
ADD        : 'ADD';
DROP       : 'DROP';

// FOREACH is defined here, immediately before ID, so it takes the last keyword
// token id and does not shift the ids of the keyword tokens above it — keeping
// the post-generation hand patches (which reference tokens by name) applicable
// with a minimal 3-way merge. It must precede ID so "FOREACH" lexes as the
// keyword rather than a generic identifier.
FOREACH: 'FOREACH';

// EXPLAIN and PROFILE are defined here for the SAME reason FOREACH is, and must
// stay in this position: immediately before ID and after every other keyword, so
// they take the last keyword token ids and shift no keyword token id above them.
// They must precede ID so that "EXPLAIN"/"PROFILE" lex as their own keyword
// rather than as a generic identifier.
//
// They are also listed in the parser's `symbol` rule, alongside COUNT/FILTER/
// EXTRACT/ANY/NONE/SINGLE. Without that, promoting these two words to tokens
// would have DELETED them from the accepted language wherever an identifier is
// legal: `MATCH (explain) RETURN explain` parses at every earlier revision,
// because `explain` lexed as ID, and must keep parsing. Neo4j treats both as
// non-reserved for the same reason.
EXPLAIN: 'EXPLAIN';
PROFILE: 'PROFILE';

// REDUCE (rmp #2923) opens the reduce(acc = init, x IN list | expr) expression,
// the parser's reduceExpression rule. It sits after PROFILE and before ID for the
// reason FOREACH, EXPLAIN and PROFILE do, and is listed in the parser's `symbol`
// rule for the reason EXPLAIN and PROFILE are: `reduce` lexed as ID before this
// token existed, so it must stay usable as a variable, label, property key and
// map key.
//
// reduce() used to be a hand-written function spliced into the generated parser
// (gen-patches.patch). Adaptive prediction simulates the ATN, which did not know
// it, so any decision that looked past a reduce() call rejected the `|` inside
// it: `x[reduce(a = 0, y IN l | a)]` failed to parse.
REDUCE: 'REDUCE';

// COLLECT (rmp #2047) opens the COLLECT { … } subquery expression, the last
// alternative of the parser's `atom` rule. It sits after REDUCE and before ID for
// the reason FOREACH, EXPLAIN, PROFILE and REDUCE do, and is listed in the
// parser's `symbol` rule for the reason they are: `collect` lexed as ID before
// this token existed, so the collect() aggregate and every variable, label,
// property key and map key spelt `collect` must keep parsing.
COLLECT: 'COLLECT';

// USING, INDEX, JOIN, SCAN and SEEK (rmp #2165) spell the planner hints that may
// follow a MATCH pattern: USING INDEX [SEEK] v:L(p), USING SCAN v:L and USING
// JOIN ON v. They sit after COLLECT and before ID for the reason FOREACH,
// EXPLAIN, PROFILE, REDUCE and COLLECT do, and are listed in the parser's
// `symbol` rule for the reason those are: each lexed as ID before, so
// `MATCH (index) RETURN index` must keep parsing.
USING: 'USING';
INDEX: 'INDEX';
JOIN: 'JOIN';
SCAN: 'SCAN';
SEEK: 'SEEK';

// DOUBLEBAR is the GQL concatenation operator `||` (rmp #3368, GitHub #35;
// ISO/IEC 39075:2024 GQL §20.23 <concatenation operator>, Neo4j Cypher 5/25
// *String concatenation operators*). It sits after the keywords and before ID
// for the reason FOREACH does: keyword token ids stay unchanged and only ID and
// the tokens below it move by +1. Longest match lexes `||` as DOUBLEBAR and a
// single `|` as STICK; no rule accepted two adjacent STICK tokens before.
DOUBLEBAR: '||';

// REGEX_MATCH is the regular expression operator `=~` (rmp #4100), openCypher's
// RegularExpression, a string predicate like STARTS WITH. Without a token of its
// own it was read as a comparison. It sits after DOUBLEBAR and before ID for the
// reason FOREACH does. `= ~` is not the operator.
REGEX_MATCH: '=~';

ID: LetterOrDigit+;

// ESC_LITERAL is openCypher's EscapedSymbolicName (rmp #3150): one or more
// back-to-back backtick-quoted runs, each holding any character but a backtick,
// so a doubled backtick inside a quoted name is an escaped one — `a``b` is the
// single name a`b. Source: opencypher/openCypher 1.0.0-M23 (007895af)
// grammar/basic-grammar.xml, production EscapedSymbolicName ("Backticks are
// escaped with double backticks"); likewise <double grave accent> in 2024.3
// (677cbafa) grammar/openCypher.bnf. The visitor's symbolText unescapes it.
ESC_LITERAL    : ('`' ~'`'* '`')+;
CHAR_LITERAL   : '\'' (~['\\\r\n] | EscapeSequence)? '\'';
STRING_LITERAL : '"' (~["\\\r\n] | EscapeSequence)* '"';

// DIGIT's hexadecimal alternative is HexDigits, the `0x`-prefixed integer
// (rmp #3206). It used to be the single-character HexDigit, so `-` followed by
// any of a-f lexed as one negative "number": `a-c` became `a` and DIGIT `-c`,
// and failed to parse. openCypher's <unsigned hexadecimal integer> is
// `{ 0x | 0X } { [ <underscore> ] <hex digit> }...` (opencypher/openCypher
// 677cbafa, grammar/openCypher.bnf). The `'0'` alternative keeps the one
// HexDigit case the parser relies on: normalizeVarlenBounds writes a lower
// bound of zero as `-0` (cypher/parser/normalize.go), which must stay one DIGIT
// token. A bare `0` still lexes as ID, which precedes DIGIT.
DIGIT : SUB? (HexDigits | OctalDigit | Digits | '0' | FLOAT);
// Both parts of a decimal and the exponent are DecDigits, which may begin with 0
// (rmp #3204): openCypher's <unsigned decimal in common notation> is
// `<unsigned decimal integer> <period> <unsigned decimal integer>` and its
// <exponent> is a <signed decimal integer>, where <unsigned decimal integer> is
// `<digit> [ { [ <underscore> ] <digit> }... ]` (677cbafa,
// grammar/openCypher.bnf). With Digits, which must begin with 1-9, `1.0e-3`
// lexed as `1`, `.`, `0e`, `-3` and failed to parse.
FLOAT : (DecDigits '.' DecDigits | '.' DecDigits) ExponentPart? [fd]? | Digits (ExponentPart [fd]? | [fd]);

WS           : [ \t\r\n\u000C]+ -> channel(HIDDEN);
COMMENT      : '/*' .*? '*/'    -> channel(COMMENTS);
LINE_COMMENT : '//' ~[\r\n]*    -> channel(COMMENTS);
// ERRCHAR matches any character no rule above accepts. It is NOT a licence to
// ignore such input: collectErrCharErrors in cypher/parser/parse.go reports every
// ERRCHAR token as a syntax error, because hiding them silently deleted the
// character and answered a different query (rmp #2167).
ERRCHAR      : .                -> channel(HIDDEN);

// EscapeSequence is openCypher's EscapedChar (1.0.0-M23, 007895af,
// grammar/basic-grammar.xml). The eight digits of `\U` are the four that `\u` has
// and four characters. validateEscapes in cypher/parser/escape.go refuses every
// other escape before the lexer runs, a wrong case included, which this
// case-insensitive grammar cannot tell (rmp #4101).
fragment EscapeSequence:
    '\\' [btnfr"'\\]
    | '\\' 'u' HexDigit HexDigit HexDigit HexDigit
;

fragment ExponentPart: [e] [+-]? DecDigits;

fragment HexDigits  : '0x' HexDigit ((HexDigit | '_')* HexDigit)?;
fragment HexDigit   : [0-9a-f];
fragment OctalDigit : '0' Digits;
fragment Digits     : [1-9] ([0-9_]* [0-9])?;
fragment DecDigits  : [0-9] ([0-9_]* [0-9])?;

fragment LetterOrDigit: Letter | [0-9];

Letter:
    [a-z_]
    | ~[\u0000-\u007F\uD800-\uDBFF] // covers all characters above 0x7F which are not a surrogate
    | [\uD800-\uDBFF] [\uDC00-\uDFFF]
; // covers UTF-16 surrogate pairs encodings for U+10000 to U+10FFFF