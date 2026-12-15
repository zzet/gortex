#include <tree_sitter/parser.h>

#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

enum TokenType {
  NEWLINE,
  INDENT,
  DEDENT,
  CSS_PROPERTY_NAME,
  CSS_SELECTOR,
  CSS_VALUE,
  CSS_STRING,
  CSS_NUMBER_VALUE,
  CSS_UNIT,
  CSS_OPERATOR,
  CSS_COMMENT,
};

static bool is_digit(int32_t c) {
  return c >= '0' && c <= '9';
}

static bool is_alpha(int32_t c) {
  return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z');
}

static bool is_ident(int32_t c) {
  return is_alpha(c) || is_digit(c) || c == '_' || c == '-';
}

static bool is_property_char(int32_t c) {
  return is_ident(c) || c == '$' || c == '#' || c == '@' || c == '.' || c == '&' || c == '!' || c == '^';
}

static bool is_selector_start(int32_t c) {
  return c == '.' || c == '#' || c == '%' || c == '&' || c == '@' || c == ':' || c == '!' || c == '^';
}

static bool is_value_start(int32_t c) {
  return is_alpha(c) || c == '_' || c == '$' || c == '#' || c == '-';
}

static bool is_value_char(int32_t c) {
  return is_ident(c) || c == '$' || c == '#' || c == '%' || c == '.';
}

static bool is_operator_char(int32_t c) {
  return c == ',' || c == '>' || c == '+' || c == '-' || c == '~' || c == '*' ||
         c == '/' || c == '[' || c == ']' || c == '=' || c == ':' || c == ';';
}

static bool word_eq(const char *word, unsigned length, const char *reserved) {
  unsigned i = 0;
  while (reserved[i] != '\0') {
    if (i == length || word[i] != reserved[i]) return false;
    i++;
  }
  return i == length;
}

static bool is_imba_reserved_word(const char *word, unsigned length) {
  return word_eq(word, length, "and") ||
         word_eq(word, length, "as") ||
         word_eq(word, length, "await") ||
         word_eq(word, length, "break") ||
         word_eq(word, length, "catch") ||
         word_eq(word, length, "class") ||
         word_eq(word, length, "const") ||
         word_eq(word, length, "continue") ||
         word_eq(word, length, "def") ||
         word_eq(word, length, "delete") ||
         word_eq(word, length, "do") ||
         word_eq(word, length, "else") ||
         word_eq(word, length, "export") ||
         word_eq(word, length, "extend") ||
         word_eq(word, length, "false") ||
         word_eq(word, length, "for") ||
         word_eq(word, length, "from") ||
         word_eq(word, length, "get") ||
         word_eq(word, length, "global") ||
         word_eq(word, length, "if") ||
         word_eq(word, length, "import") ||
         word_eq(word, length, "in") ||
         word_eq(word, length, "isa") ||
         word_eq(word, length, "is") ||
         word_eq(word, length, "isnt") ||
         word_eq(word, length, "let") ||
         word_eq(word, length, "local") ||
         word_eq(word, length, "new") ||
         word_eq(word, length, "no") ||
         word_eq(word, length, "not") ||
         word_eq(word, length, "null") ||
         word_eq(word, length, "of") ||
         word_eq(word, length, "or") ||
         word_eq(word, length, "return") ||
         word_eq(word, length, "set") ||
         word_eq(word, length, "super") ||
         word_eq(word, length, "this") ||
         word_eq(word, length, "throw") ||
         word_eq(word, length, "true") ||
         word_eq(word, length, "try") ||
         word_eq(word, length, "typeof") ||
         word_eq(word, length, "unless") ||
         word_eq(word, length, "until") ||
         word_eq(word, length, "var") ||
         word_eq(word, length, "while") ||
         word_eq(word, length, "yes");
}

// Tree-sitter saves this state between tokens. A tab advances eight columns,
// so even 32 tabs overflow an 8-bit indent. The zero base is implicit.
#define STATE_HEADER_SIZE 4
#define INDENT_CAPACITY (1 + (TREE_SITTER_SERIALIZATION_BUFFER_SIZE - STATE_HEADER_SIZE) / sizeof(uint16_t))

typedef struct {
  uint16_t indent_length_stack[INDENT_CAPACITY];
  uint16_t indent_length_stack_size;
  uint16_t pending_dedents;
  bool after_css_number;
  bool emitted_css_eof_newline;
} Scanner;

#ifdef __GNUC__
#define TS_IMBA_SCANNER_FN __attribute__((visibility("hidden")))
#else
#define TS_IMBA_SCANNER_FN
#endif

static void scanner_deserialize(Scanner *scanner, const char *buffer, unsigned length) {
  scanner->indent_length_stack_size = 1;
  scanner->indent_length_stack[0] = 0;
  scanner->pending_dedents = 0;
  scanner->after_css_number = false;
  scanner->emitted_css_eof_newline = false;

  if (!buffer || length < STATE_HEADER_SIZE || length > TREE_SITTER_SERIALIZATION_BUFFER_SIZE) return;
  unsigned bytes = length - STATE_HEADER_SIZE;
  if (bytes % sizeof(uint16_t) != 0) return;

  memcpy(&scanner->pending_dedents, buffer, sizeof(uint16_t));
  scanner->after_css_number = buffer[2] != 0;
  scanner->emitted_css_eof_newline = buffer[3] != 0;
  memcpy(scanner->indent_length_stack + 1, buffer + STATE_HEADER_SIZE, bytes);
  scanner->indent_length_stack_size += bytes / sizeof(uint16_t);
}

static unsigned scanner_serialize(Scanner *scanner, char *buffer) {
  unsigned bytes = (scanner->indent_length_stack_size - 1) * sizeof(uint16_t);
  memcpy(buffer, &scanner->pending_dedents, sizeof(uint16_t));
  buffer[2] = scanner->after_css_number;
  buffer[3] = scanner->emitted_css_eof_newline;
  memcpy(buffer + STATE_HEADER_SIZE, scanner->indent_length_stack + 1, bytes);
  return STATE_HEADER_SIZE + bytes;
}

static void advance(TSLexer *lexer, bool skip) {
  lexer->advance(lexer, skip);
}

static bool has_css_token(const bool *valid_symbols) {
  return valid_symbols[CSS_PROPERTY_NAME] ||
         valid_symbols[CSS_SELECTOR] ||
         valid_symbols[CSS_VALUE] ||
         valid_symbols[CSS_STRING] ||
         valid_symbols[CSS_NUMBER_VALUE] ||
         valid_symbols[CSS_UNIT] ||
         valid_symbols[CSS_OPERATOR] ||
         valid_symbols[CSS_COMMENT];
}

static bool scan_css_string(TSLexer *lexer, const bool *valid_symbols) {
  if (!valid_symbols[CSS_STRING]) return false;

  int32_t quote = lexer->lookahead;
  if (quote != '"' && quote != '\'' && quote != '`') return false;

  advance(lexer, false);
  while (lexer->lookahead && lexer->lookahead != '\n') {
    if (lexer->lookahead == '\\') {
      advance(lexer, false);
      if (lexer->lookahead && lexer->lookahead != '\n') advance(lexer, false);
      continue;
    }

    if (lexer->lookahead == quote) {
      advance(lexer, false);
      lexer->mark_end(lexer);
      lexer->result_symbol = CSS_STRING;
      return true;
    }

    advance(lexer, false);
  }

  return false;
}

static bool scan_css_number_or_numeric_property(Scanner *scanner, TSLexer *lexer, const bool *valid_symbols) {
  if (!is_digit(lexer->lookahead)) return false;

  while (is_digit(lexer->lookahead) || lexer->lookahead == '_') {
    advance(lexer, false);
  }

  if (lexer->lookahead == '.') {
    advance(lexer, false);
    while (is_digit(lexer->lookahead) || lexer->lookahead == '_') {
      advance(lexer, false);
    }
  }

  lexer->mark_end(lexer);

  if (valid_symbols[CSS_PROPERTY_NAME]) {
    while (is_property_char(lexer->lookahead)) {
      advance(lexer, false);
    }

    if (lexer->lookahead == ':') {
      lexer->mark_end(lexer);
      lexer->result_symbol = CSS_PROPERTY_NAME;
      scanner->after_css_number = false;
      return true;
    }
  }

  if (valid_symbols[CSS_NUMBER_VALUE]) {
    lexer->result_symbol = CSS_NUMBER_VALUE;
    scanner->after_css_number = true;
    return true;
  }

  return false;
}

static bool scan_css_word(TSLexer *lexer, const bool *valid_symbols) {
  int32_t start = lexer->lookahead;
  if (!is_value_start(start) && !is_selector_start(start)) return false;
  if (start == '#' && lexer->get_column(lexer) == 0) return false;

  bool selector_like = is_selector_start(start);
  char word[32];
  unsigned word_length = 0;
  if (!selector_like && word_length < sizeof(word)) word[word_length++] = (char)start;
  advance(lexer, false);

  if (start == '#' && lexer->lookahead == ' ' && valid_symbols[CSS_COMMENT]) {
    while (lexer->lookahead && lexer->lookahead != '\n') {
      advance(lexer, false);
    }
    lexer->mark_end(lexer);
    lexer->result_symbol = CSS_COMMENT;
    return true;
  }

  if (start == '#' && lexer->lookahead == '#' && valid_symbols[CSS_COMMENT]) {
    advance(lexer, false);
    if (lexer->lookahead == '#') {
      advance(lexer, false);
      unsigned hashes = 0;
      while (lexer->lookahead) {
        if (lexer->lookahead == '#') {
          hashes++;
        } else {
          hashes = 0;
        }
        advance(lexer, false);
        if (hashes == 3) {
          lexer->mark_end(lexer);
          lexer->result_symbol = CSS_COMMENT;
          return true;
        }
      }

      lexer->mark_end(lexer);
      lexer->result_symbol = CSS_COMMENT;
      return true;
    }
  }

  while (selector_like ? is_property_char(lexer->lookahead) : is_value_char(lexer->lookahead)) {
    if (!selector_like && word_length < sizeof(word)) word[word_length++] = (char)lexer->lookahead;
    advance(lexer, false);
  }

  if (lexer->lookahead == ':' && valid_symbols[CSS_PROPERTY_NAME]) {
    lexer->mark_end(lexer);
    lexer->result_symbol = CSS_PROPERTY_NAME;
    return true;
  }

  lexer->mark_end(lexer);

  if (selector_like && valid_symbols[CSS_SELECTOR]) {
    lexer->result_symbol = CSS_SELECTOR;
    return true;
  }

  if (!selector_like && is_imba_reserved_word(word, word_length) && lexer->lookahead != '(') {
    return false;
  }

  if (valid_symbols[CSS_VALUE]) {
    lexer->result_symbol = CSS_VALUE;
    return true;
  }

  if (selector_like && valid_symbols[CSS_VALUE]) {
    lexer->result_symbol = CSS_VALUE;
    return true;
  }

  return false;
}

static bool scan_css(Scanner *scanner, TSLexer *lexer, const bool *valid_symbols) {
  if (!has_css_token(valid_symbols)) return false;

  bool skipped_space = false;
  while (lexer->lookahead == ' ' || lexer->lookahead == '\t') {
    skipped_space = true;
    advance(lexer, true);
  }

  lexer->mark_end(lexer);

  if (lexer->get_column(lexer) == 0) return false;

  bool may_scan_unit = scanner->after_css_number && !skipped_space;

  if (lexer->lookahead == '\n' || lexer->eof(lexer)) {
    scanner->after_css_number = false;
    return false;
  }

  if (scan_css_string(lexer, valid_symbols)) {
    scanner->after_css_number = false;
    return true;
  }

  if (scan_css_number_or_numeric_property(scanner, lexer, valid_symbols)) return true;

  if (may_scan_unit && valid_symbols[CSS_UNIT] && (is_alpha(lexer->lookahead) || lexer->lookahead == '%')) {
    do {
      advance(lexer, false);
    } while (is_alpha(lexer->lookahead) || lexer->lookahead == '%');
    lexer->mark_end(lexer);
    lexer->result_symbol = CSS_UNIT;
    scanner->after_css_number = false;
    return true;
  }

  if (valid_symbols[CSS_OPERATOR] && is_operator_char(lexer->lookahead)) {
    do {
      advance(lexer, false);
    } while (is_operator_char(lexer->lookahead));
    lexer->mark_end(lexer);
    lexer->result_symbol = CSS_OPERATOR;
    scanner->after_css_number = false;
    return true;
  }

  if (scan_css_word(lexer, valid_symbols)) {
    scanner->after_css_number = false;
    return true;
  }

  if (skipped_space) scanner->after_css_number = false;
  return false;
}

static bool emit_dedent(Scanner *scanner, TSLexer *lexer, const bool *valid_symbols) {
  if (!valid_symbols[DEDENT]) return false;
  if (scanner->pending_dedents > 0) scanner->pending_dedents--;
  lexer->result_symbol = DEDENT;
  return true;
}

static bool scanner_scan(Scanner *scanner, TSLexer *lexer, const bool *valid_symbols) {
  lexer->mark_end(lexer);

  if (scanner->pending_dedents > 0) {
    return emit_dedent(scanner, lexer, valid_symbols);
  }

  while (lexer->lookahead == '\t') {
    scanner->after_css_number = false;
    advance(lexer, true);
  }

  if (lexer->eof(lexer)) {
    if (scanner->indent_length_stack_size > 1) {
      // CSS rules require a line terminator before an EOF dedent.
      if (!scanner->emitted_css_eof_newline && valid_symbols[NEWLINE] && has_css_token(valid_symbols)) {
        scanner->emitted_css_eof_newline = true;
        scanner->after_css_number = false;
        lexer->result_symbol = NEWLINE;
        return true;
      }

      scanner->indent_length_stack_size--;
      scanner->after_css_number = false;
      return emit_dedent(scanner, lexer, valid_symbols);
    }

    if (valid_symbols[NEWLINE]) {
      scanner->after_css_number = false;
      lexer->result_symbol = NEWLINE;
      return true;
    }

    return false;
  }

  scanner->emitted_css_eof_newline = false;

  bool skipped_space = false;
  while (lexer->lookahead == ' ') {
    skipped_space = true;
    advance(lexer, true);
  }

  // A callback block can end immediately before its call's closing paren.
  if (lexer->lookahead == ')' && valid_symbols[DEDENT] && scanner->indent_length_stack_size > 1) {
    scanner->indent_length_stack_size--;
    scanner->after_css_number = false;
    return emit_dedent(scanner, lexer, valid_symbols);
  }

  // Consume CRLF in the scanner so the generated lexer cannot discard
  // the newline as whitespace before indentation has been measured.
  if (lexer->lookahead == '\r') advance(lexer, false);
  if (skipped_space && lexer->lookahead != '\n') {
    scanner->after_css_number = false;
    return scan_css(scanner, lexer, valid_symbols);
  }

  if (lexer->lookahead != '\n') {
    return scan_css(scanner, lexer, valid_symbols);
  }

  scanner->after_css_number = false;
  advance(lexer, false);

  uint32_t indent_length = 0;
  bool saw_tab = false;
  for (;;) {
    if (lexer->lookahead == '\r') advance(lexer, false);
    if (lexer->lookahead == '\n') {
      indent_length = 0;
      saw_tab = false;
      advance(lexer, false);
    } else if (lexer->lookahead == '\t') {
      saw_tab = true;
      indent_length += 8;
      advance(lexer, false);
    } else if (!saw_tab && lexer->lookahead == ' ') {
      // Spaces after a tab can be content in an interpolated string.
      indent_length++;
      advance(lexer, false);
    } else {
      break;
    }
  }

  if (indent_length > UINT16_MAX) indent_length = UINT16_MAX;
  uint16_t current_indent = scanner->indent_length_stack[scanner->indent_length_stack_size - 1];

  if (indent_length > current_indent) {
    if (!valid_symbols[INDENT] || scanner->indent_length_stack_size >= INDENT_CAPACITY) return false;
    scanner->indent_length_stack[scanner->indent_length_stack_size++] = (uint16_t)indent_length;
    lexer->mark_end(lexer);
    lexer->result_symbol = INDENT;
    return true;
  }

  if (indent_length < current_indent) {
    uint16_t dedent_count = 0;
    while (scanner->indent_length_stack_size > 1 && indent_length < scanner->indent_length_stack[scanner->indent_length_stack_size - 1]) {
      scanner->indent_length_stack_size--;
      dedent_count++;
    }

    if (dedent_count > 0) {
      if (valid_symbols[DEDENT]) {
        scanner->pending_dedents = dedent_count - 1;
        lexer->result_symbol = DEDENT;
        return true;
      }

      if (valid_symbols[NEWLINE]) {
        scanner->pending_dedents = dedent_count;
        lexer->mark_end(lexer);
        lexer->result_symbol = NEWLINE;
        return true;
      }
    }

    return false;
  }

  if (valid_symbols[NEWLINE]) {
    lexer->mark_end(lexer);
    lexer->result_symbol = NEWLINE;
    return true;
  }

  return false;
}

TS_IMBA_SCANNER_FN void *tree_sitter_imba_external_scanner_create(void) {
  Scanner *scanner = calloc(1, sizeof(Scanner));
  scanner_deserialize(scanner, NULL, 0);
  return scanner;
}

TS_IMBA_SCANNER_FN bool tree_sitter_imba_external_scanner_scan(void *payload, TSLexer *lexer, const bool *valid_symbols) {
  return scanner_scan((Scanner *)payload, lexer, valid_symbols);
}

TS_IMBA_SCANNER_FN unsigned tree_sitter_imba_external_scanner_serialize(void *payload, char *buffer) {
  return scanner_serialize((Scanner *)payload, buffer);
}

TS_IMBA_SCANNER_FN void tree_sitter_imba_external_scanner_deserialize(void *payload, const char *buffer, unsigned length) {
  scanner_deserialize((Scanner *)payload, buffer, length);
}

TS_IMBA_SCANNER_FN void tree_sitter_imba_external_scanner_destroy(void *payload) {
  free(payload);
}
