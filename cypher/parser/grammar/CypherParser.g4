/*
 [The "BSD licence"]
 Copyright (c) 2022 Boris Zhguchev
 All rights reserved.

 Redistribution and use in source and binary forms with or without
 modification are permitted provided that the following conditions
 are met:
 1. Redistributions of source code must retain the above copyright
    notice this list of conditions and the following disclaimer.
 2. Redistributions in binary form must reproduce the above copyright
    notice this list of conditions and the following disclaimer in the
    documentation and/or other materials provided with the distribution.
 3. The name of the author may not be used to endorse or promote products
    derived from this software without specific prior written permission.

 THIS SOFTWARE IS PROVIDED BY THE AUTHOR ``AS IS'' AND ANY EXPRESS OR
 IMPLIED WARRANTIES INCLUDING BUT NOT LIMITED TO THE IMPLIED WARRANTIES
 OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE ARE DISCLAIMED.
 IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR ANY DIRECT INDIRECT
 INCIDENTAL SPECIAL EXEMPLARY OR CONSEQUENTIAL DAMAGES (INCLUDING BUT
 NOT LIMITED TO PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE
 DATA OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
 THEORY OF LIABILITY WHETHER IN CONTRACT STRICT LIABILITY OR TORT
 (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE OF
 THIS SOFTWARE EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
*/

// $antlr-format alignTrailingComments true, columnLimit 150, minEmptyLines 1, maxEmptyLinesToKeep 1, reflowComments false, useTab false
// $antlr-format allowShortRulesOnASingleLine false, allowShortBlocksOnASingleLine true, alignSemicolons hanging, alignColons hanging

parser grammar CypherParser;

options {
    tokenVocab = CypherLexer;
}

// script accepts an optional EXPLAIN / PROFILE statement prefix ahead of the
// query, as Neo4j does. The two differ in EXECUTION, not in syntax: EXPLAIN
// plans the query and runs nothing, PROFILE runs it and reports what each
// operator cost. The grammar records only which prefix was written; the engine
// decides what that means (see cypher.PlanMode).
//
// The prefix is spelt inline here rather than in a rule of its own on purpose:
// a new parser rule shifts every later rule index, which invalidates the
// CypherParserRULE_* constants the hand-written post-generation patches append
// by name (see cypher/parser/grammar/README.md). An added alternative inside an
// existing rule shifts no rule index.
//
// It is unambiguous even though `symbol` also accepts EXPLAIN and PROFILE: no
// alternative of `query` can begin with a symbol, so a leading EXPLAIN/PROFILE
// token can only be this prefix.
script
    : (EXPLAIN | PROFILE)? query SEMI? EOF
    ;

// statements
query
    : regularQuery
    | standaloneCall
    ;

regularQuery
    : singleQuery unionSt*
    ;

singleQuery
    : singlePartQ
    | multiPartQ
    ;

standaloneCall
    : CALL invocationName parenExpressionChain? (YIELD (MULT | yieldItems))?
    ;

returnSt
    : RETURN projectionBody
    ;

withSt
    : WITH projectionBody where?
    ;

skipSt
    : SKIP_W expression
    ;

limitSt
    : LIMIT expression
    ;

projectionBody
    : DISTINCT? projectionItems orderSt? skipSt? limitSt?
    ;

projectionItems
    : (MULT | projectionItem) (COMMA projectionItem)*
    ;

projectionItem
    : expression (AS symbol)?
    ;

orderItem
    : expression (ASCENDING | ASC | DESCENDING | DESC)?
    ;

orderSt
    : ORDER BY orderItem (COMMA orderItem)*
    ;

// The second alternative lets a query end with a CALL { … } subquery, with or
// without IN TRANSACTIONS (rmp #3201), as Neo4j allows for a unit subquery
// (Query.checkLastClause, neo4j/neo4j 2994b43b). It is spelt inline, like the
// CALL alternative of readingStatement, so no rule index moves; the visitor
// refuses a concluding subquery that returns columns.
singlePartQ
    : readingStatement* (returnSt | updatingStatement+ returnSt?)
    | readingStatement* CALL LBRACE regularQuery RBRACE (IN ID (OF expression ID)?)?
    ;

// multiPartQ follows openCypher's oC_MultiPartQuery, where the reading clauses
// are INSIDE the repeated group: `( oC_ReadingClause* oC_UpdatingClause*
// oC_With )+ oC_SinglePartQuery` (opencypher/openCypher 1.0.0-M23 (007895af)
// grammar/cypher.xml; likewise 677cbafa grammar/openCypher.bnf, where a query is
// a sequence of clauses). Upstream had `readingStatement*` outside the group,
// so `WITH … MATCH … WITH … RETURN` did not parse and a hand-written
// MultiPartQ() in gen-patches.patch replaced the generated body. That body
// decided by scanning tokens for WITH and RETURN, so it misread a WITH after a
// CALL { … RETURN … } subquery (rmp #3211) and a keyword used as a name
// (rmp #3210), and it looped forever when a WITH clause failed to parse
// (rmp #3205). With the group corrected the generated body is used unchanged.
multiPartQ
    : (readingStatement* updatingStatement* withSt)+ singlePartQ
    ;

// matchSt carries the planner hints (rmp #2165) between the pattern and WHERE,
// where Neo4j places them. The pattern and WHERE are spelt inline instead of
// through patternWhere, which EXISTS { } and COUNT { } share and which must not
// accept hints; the hint forms are inline alternatives so no rule index moves
// (see the note on `script`). The optional symbol before INDEX admits the typed
// forms (USING RANGE|TEXT|POINT INDEX) only so the visitor can reject them with
// a message naming GoGraph's index kinds.
matchSt
    : OPTIONAL? MATCH pattern (
        USING (
            symbol? INDEX SEEK? symbol COLON name LPAREN name RPAREN
            | SCAN symbol COLON name
            | JOIN ON symbol (COMMA symbol)*
        )
    )* where?
    ;

unwindSt
    : UNWIND expression AS symbol
    ;

readingStatement
    : matchSt
    | unwindSt
    | queryCallSt
    // CALL { … } inline subquery (rmp #2046). Spelt inline rather than as a rule
    // of its own so no rule index moves (see the note on `script`). It is told
    // apart from queryCallSt by the LBRACE after CALL.
    //
    // The optional `IN TRANSACTIONS [OF n ROW|ROWS]` suffix (rmp #3201) spells
    // TRANSACTIONS and ROW/ROWS as ID tokens rather than keywords, so no token
    // id moves and `rows`, `row` and `transactions` stay ordinary identifiers;
    // the visitor checks the two words.
    | CALL LBRACE regularQuery RBRACE (IN ID (OF expression ID)?)?
    ;

updatingStatement
    : createSt
    | mergeSt
    | deleteSt
    | setSt
    | removeSt
    | foreachSt
    ;

deleteSt
    : DETACH? DELETE expressionChain
    ;

removeSt
    : REMOVE removeItem (COMMA removeItem)*
    ;

// The second alternative is openCypher's <remove property item>, a <postfix
// expression> (opencypher/openCypher 677cbafa, grammar/openCypher.bnf): any
// sequence of property lookups, subscripts and slices after the atom, so
// `REMOVE l[0].q` parses (rmp #3221), and `REMOVE n['k']` removes a property
// named by a key computed per row (rmp #3223, the Neo4j 5.24 dynamic-key form).
// It used to be `propertyExpression`, property lookups only. The visitor
// accepts a target ending in a property lookup or a single-index subscript.
removeItem
    : symbol nodeLabels
    | atom (DOT name | LBRACK (expression? RANGE expression? | expression) RBRACK)*
    ;

// Local modification (rmp #4109): the parentheses may be left out before YIELD, as in
// `CALL p YIELD x RETURN x`, which is `CALL p() YIELD x RETURN x`. The visitor gives both the
// same call. Without YIELD they are needed, as in openCypher's InQueryCall.
queryCallSt
    : CALL invocationName (parenExpressionChain (YIELD yieldItems)? | YIELD yieldItems)
    ;

parenExpressionChain
    : LPAREN expressionChain? RPAREN
    ;

yieldItems
    : yieldItem (COMMA yieldItem)* where?
    ;

yieldItem
    : (symbol AS)? symbol
    ;

mergeSt
    : MERGE patternPart mergeAction*
    ;

mergeAction
    : ON (MATCH | CREATE) setSt
    ;

setSt
    : SET setItem (COMMA setItem)*
    ;

// The first alternative is openCypher's <set property item>,
// `<postfix expression> <equals operator> <value expression>` (opencypher/
// openCypher 677cbafa, grammar/openCypher.bnf): one or more property lookups,
// subscripts and slices after the atom, so `SET l[0].q = 1` parses (rmp #3220).
// A target ending in a single-index subscript sets a property named by a key
// computed per row, `SET n['k'] = 1` (rmp #3223, the Neo4j 5.24 dynamic-key
// form); the visitor rejects a target ending in a slice. Requiring at least one
// postfix keeps a bare symbol out of this alternative, so the whole-entity forms
// below stay unambiguous.
setItem
    : atom (DOT name | LBRACK (expression? RANGE expression? | expression) RBRACK)+ ASSIGN expression
    | symbol (ASSIGN | ADD_ASSIGN) expression
    | symbol nodeLabels
    ;

nodeLabels
    : (COLON name)+
    ;

createSt
    : CREATE pattern
    ;

patternWhere
    : pattern where?
    ;

where
    : WHERE expression
    ;

pattern
    : patternPart (COMMA patternPart)*
    ;

expression
    : xorExpression (OR xorExpression)*
    ;

xorExpression
    : andExpression (XOR andExpression)*
    ;

andExpression
    : notExpression (AND notExpression)*
    ;

// NOT* is openCypher's NotExpression, `{ NOT } ComparisonExpression` (rmp #4109).
notExpression
    : NOT* comparisonExpression
    ;

comparisonExpression
    : predicateExpression (comparisonSigns predicateExpression)*
    ;

comparisonSigns
    : ASSIGN
    | LE
    | GE
    | GT
    | LT
    | NOT_EQUAL
    ;

addSubExpression
    : multDivExpression ((PLUS | SUB | DOUBLEBAR) multDivExpression)*
    ;

multDivExpression
    : powerExpression ((MULT | DIV | MOD) powerExpression)*
    ;

powerExpression
    : unaryAddSubExpression (CARET unaryAddSubExpression)*
    ;

// A sign is a token of its own, never a part of a number (rmp #4109), and `- -1` has two. The
// visitor joins a minus to the number it stands before, so that the least integer can be written.
unaryAddSubExpression
    : (PLUS | SUB)* propertyOrLabelExpression
    ;

// Local modification (rmp #4100): the string, list and null predicates stand
// between the comparisons and the additions, chain from left to right, and take
// an addition as their right operand, as openCypher's
// StringListNullPredicateExpression does (1.0.0-M23, 007895af,
// grammar/basic-grammar.xml). Upstream had them as postfixes of the operand of
// a sign (atomicExpression), which binds them tighter than the arithmetic:
// `a + b IS NULL` was `a + (b IS NULL)`. The rule keeps the place of
// atomicExpression, so no rule index moves.
predicateExpression
    : addSubExpression (stringExpression | listExpression | nullExpression)*
    ;

listExpression
    : IN addSubExpression
    ;

stringExpression
    : stringExpPrefix addSubExpression
    ;

stringExpPrefix
    : STARTS WITH
    | ENDS WITH
    | CONTAINS
    | REGEX_MATCH
    ;

nullExpression
    : IS NOT? NULL_W
    ;

// Local modification (rmp #2918): list subscripts and slices are postfix
// operators of the operand, interleaved freely with property lookups and
// followed by an optional label test, as in openCypher's
// oC_NonArithmeticOperatorExpression. The leading `(DOT name)*` run stays in
// propertyExpression, which REMOVE also uses and which must not accept a
// subscript there.
propertyOrLabelExpression
    : propertyExpression (LBRACK (expression? RANGE expression? | expression) RBRACK (DOT name)*)* nodeLabels?
    ;

propertyExpression
    : atom (DOT name)*
    ;

// Local modification (rmp #4108): shortestPathPattern. The visitor refuses it in CREATE and
// MERGE, and the semantic analysis refuses one without a name.
patternPart
    : (symbol ASSIGN)? (patternElem | shortestPathPattern)
    ;

patternElem
    : nodePattern patternElemChain*
    | LPAREN patternElem RPAREN
    ;

patternElemChain
    : relationshipPattern nodePattern
    ;

properties
    : mapLit
    | parameter
    ;

nodePattern
    : LPAREN symbol? nodeLabels? properties? RPAREN
    ;

atom
    : literal
    | parameter
    | caseExpression
    | countAll
    | listComprehension
    | patternComprehension
    | filterWith
    | relationshipsChainPattern
    | parenthesizedExpression
    | functionInvocation
    | symbol
    | subqueryExist
    | subqueryCount
    // Map projection (openCypher CIP2014-12-12): a variable followed by a
    // brace-enclosed projection list, e.g. n{.name, .age, .*, extra: 1}.
    // Listed last to keep the existing atom alternative numbering stable for
    // the hand-written post-generation patches (gen-patches.patch, sections
    // intercepting the Symbol/FunctionInvocation alternatives). ANTLR's
    // adaptive LL(*) disambiguates `symbol LBRACE …` (map projection) from a
    // bare `symbol` and from `functionInvocation` (which requires LPAREN) by
    // full look-ahead, so declaration order does not affect which alternative
    // is selected.
    | mapProjection
    // reduce(acc = init, x IN list | expr) (rmp #2923). Listed last for the
    // reason mapProjection is: an alternative added anywhere else renumbers the
    // later ones, and gen-patches.patch selects the Literal and Symbol
    // alternatives by number. `reduce(` also begins a functionInvocation, since
    // REDUCE is a `symbol`; the two are told apart by full look-ahead, because
    // only reduceExpression admits the `|` before the closing parenthesis.
    | reduceExpression
    // COLLECT { … } subquery expression (rmp #2047). Listed last, and spelt
    // inline rather than as a rule of its own, for the reasons mapProjection and
    // reduceExpression are listed last: no earlier alternative and no rule index
    // moves. `collect {` also begins a mapProjection, since COLLECT is a
    // `symbol`; full look-ahead tells them apart, because a map projection item
    // cannot begin a query.
    | COLLECT LBRACE regularQuery RBRACE
    ;

// mapProjection is the map-projection expression (openCypher CIP2014-12-12).
// The subject is a variable; each element is one of: a property selector
// (`.name`), the all-properties selector (`.*`), a literal entry
// (`key: expression`), or a variable selector (`var`).
mapProjection
    : symbol LBRACE (mapProjectionItem (COMMA mapProjectionItem)*)? RBRACE
    ;

mapProjectionItem
    : DOT MULT            // .*  — all-properties selector
    | DOT name            // .name — property selector
    | name COLON expression  // key: expression — literal entry
    | symbol              // var — variable selector
    ;

lhs
    : symbol ASSIGN
    ;

relationshipPattern
    : LT SUB relationDetail? SUB GT?
    | SUB relationDetail? SUB GT?
    ;

relationDetail
    : LBRACK symbol? relationshipTypes? rangeLit? properties? RBRACK
    ;

relationshipTypes
    : COLON name (STICK COLON? name)*
    ;

unionSt
    : UNION ALL? singleQuery
    ;

// The three body forms are those the openCypher 2024.3 BNF derives for
// `subquery expression argument`. `readingStatement+` covers the RETURN-less
// statement block (a lone MATCH, for example): openCypher makes the trailing
// `primitive result statement` optional, so `EXISTS { MATCH (a)-->(b) }` is
// well formed. It is a separate alternative rather than a relaxation of
// `regularQuery` because `singlePartQ` must keep requiring a RETURN or an
// updating clause at statement level.
subqueryExist
    : EXISTS LBRACE (regularQuery | patternWhere | readingStatement+) RBRACE
    ;

subqueryCount
    : COUNT LBRACE (regularQuery | patternWhere | readingStatement+) RBRACE
    ;

invocationName
    : symbol (DOT symbol)*
    ;

functionInvocation
    : invocationName LPAREN DISTINCT? expressionChain? RPAREN
    ;

parenthesizedExpression
    : LPAREN expression RPAREN
    ;

filterWith
    : (ALL | ANY | NONE | SINGLE) LPAREN filterExpression RPAREN
    ;

patternComprehension
    : LBRACK lhs? relationshipsChainPattern where? STICK expression RBRACK
    ;

relationshipsChainPattern
    : nodePattern patternElemChain+
    ;

listComprehension
    : LBRACK filterExpression (STICK expression)? RBRACK
    ;

filterExpression
    : symbol IN expression where?
    ;

countAll
    : COUNT LPAREN MULT RPAREN
    ;

expressionChain
    : expression (COMMA expression)*
    ;

caseExpression
    : CASE expression? (WHEN expression THEN expression)+ (ELSE expression)? END
    ;

parameter
    : DOLLAR (symbol | numLit)
    ;

// literals
literal
    : boolLit
    | numLit
    | NULL_W
    | stringLit
    | charLit
    | listLit
    | mapLit
    ;

rangeLit
    : MULT numLit? (RANGE numLit?)?
    ;

boolLit
    : TRUE
    | FALSE
    ;

numLit
    : DIGIT
    | FLOAT
    ;

stringLit
    : STRING_LITERAL
    ;

charLit
    : CHAR_LITERAL
    ;

listLit
    : LBRACK expressionChain? RBRACK
    ;

mapLit
    : LBRACE (mapPair (COMMA mapPair)*)? RBRACE
    ;

mapPair
    : name COLON expression
    ;

// primitive ids
name
    : symbol
    | reservedWord
    ;

// EXPLAIN and PROFILE are listed here — not in reservedWord — so that they stay
// usable as ordinary identifiers (variables, labels, property keys, map keys,
// function names) now that they are lexer tokens. `MATCH (explain) RETURN
// explain` parses at every revision before they were tokenised, and promoting
// them without this would have silently removed that from the accepted
// language. Listing them in `symbol` also covers `name` (name : symbol |
// reservedWord), so they remain legal wherever a name is; listing them in BOTH
// would make `name` ambiguous.
//
// Every openCypher keyword GoGraph tokenises is listed here too (rmp #3210).
// openCypher 677cbafa (grammar/openCypher.bnf) reserves no word: <keyword> is
// <non-reserved word>, and <identifier> admits a <non-reserved word>, so each of
// them is a legal variable, alias, label and property key, as `WITH 1 AS on
// RETURN on` requires. They moved here from reservedWord rather than being
// listed in both, for the reason given above. Where a keyword reading and a
// name reading are both viable, adaptive prediction takes the lowest
// alternative, which in every rule that offers both is the keyword's:
// `RETURN null` is the null literal.
//
// DIGIT is here because a number that is also a word was always read as a name where only a
// name can stand: `(n:1)`, `(n:5e12)`, `$1`, `AS 1`. openCypher has no such name (an
// UnescapedSymbolicName begins with an IdentifierStart). In an expression it is the number, the
// lower alternative of `atom` (rmp #4109).
symbol
    : ESC_LITERAL
    | ID
    | COUNT
    | FILTER
    | EXTRACT
    | ANY
    | NONE
    | SINGLE
    | EXPLAIN
    | PROFILE
    | REDUCE
    | COLLECT
    | USING
    | INDEX
    | JOIN
    | SCAN
    | SEEK
    | ALL
    | AND
    | AS
    | ASC
    | ASCENDING
    | BY
    | CALL
    | CASE
    | CONTAINS
    | CREATE
    | DELETE
    | DESC
    | DESCENDING
    | DETACH
    | DISTINCT
    | ELSE
    | END
    | ENDS
    | EXISTS
    | FALSE
    | IN
    | IS
    | LIMIT
    | MATCH
    | MERGE
    | NOT
    | NULL_W
    | ON
    | OPTIONAL
    | OR
    | ORDER
    | REMOVE
    | RETURN
    | SET
    | SKIP_W
    | STARTS
    | THEN
    | TRUE
    | UNION
    | UNWIND
    | WHEN
    | WHERE
    | WITH
    | XOR
    | YIELD
    | SHORTESTPATH
    | ALLSHORTESTPATHS
    | DIGIT
    ;

// reservedWord holds the words GoGraph tokenises that are not openCypher
// keywords (constraint DDL words). They stay legal wherever a `name` is
// (property keys, labels, relationship types, map keys) but not as variables.
reservedWord
    : CONSTRAINT
    | DO
    | FOR
    | REQUIRE
    | UNIQUE
    | MANDATORY
    | SCALAR
    | OF
    | ADD
    | DROP
    ;

foreachSt
    : FOREACH LPAREN symbol IN expression STICK updatingStatement+ RPAREN
    ;

// reduceExpression (rmp #2923): reduce(acc = init, x IN list | expr). It is the
// last rule so that it takes the last rule index, 93 — the index the hand-written
// rule it replaces carried — and shifts no earlier rule's index.
reduceExpression
    : REDUCE LPAREN symbol ASSIGN expression COMMA filterExpression STICK expression RPAREN
    ;

// shortestPathPattern (rmp #4108): shortestPath((a)-[*]->(b)) and allShortestPaths(…), in the
// place of the pattern of a path. openCypher's grammar has neither; the form is that of Neo4j. It
// is the last rule so that it shifts no rule index.
shortestPathPattern
    : (SHORTESTPATH | ALLSHORTESTPATHS) LPAREN patternElem RPAREN
    ;
