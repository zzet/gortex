package resolver

import "strings"

// rustStdMethodNames holds method names of types that a file gets without a
// `use` of this repository: a call of one on an unknown receiver says nothing
// about a method of the same name declared here.
var rustStdMethodNames = func() map[string]bool {
	names := make(map[string]bool)
	for _, group := range []string{
		// Associated functions, called as `Vec::new()`
		"new with_capacity from_fn from_utf8 from_raw_parts now try_new current ",
		// Option, Result
		"and and_then as_deref as_deref_mut as_mut as_ref cloned copied err expect expect_err filter flatten " +
			"get_or_insert get_or_insert_with insert inspect inspect_err into_err into_ok is_err is_err_and is_none " +
			"is_none_or is_ok is_ok_and is_some is_some_and iter iter_mut map map_err map_or map_or_else ok ok_or " +
			"ok_or_else or or_else replace take take_if transpose unwrap unwrap_err unwrap_or unwrap_or_default " +
			"unwrap_or_else xor zip ",
		// Iterator
		"all any by_ref chain cmp collect collect_into count cycle dedup dedup_by dedup_by_key enumerate eq eq_by " +
			"extend filter_map find find_map flat_map fold for_each from_iter fuse ge gt intersperse into_iter " +
			"is_partitioned is_sorted is_sorted_by is_sorted_by_key last le len lt map_while max max_by max_by_key " +
			"min min_by min_by_key ne next next_back next_chunk next_if next_if_eq nth nth_back partial_cmp partition " +
			"peek peek_mut peekable position product reduce rev rfind rfold rposition scan size_hint skip skip_while " +
			"step_by sum take_while try_fold try_for_each unzip ",
		// collections, slices
		"and_modify append array_chunks as_chunks as_mut_ptr as_mut_slice as_ptr as_slice back back_mut " +
			"binary_search binary_search_by binary_search_by_key capacity chunk_by chunks chunks_exact " +
			"chunks_exact_mut chunks_mut clear clone_from_slice concat contains contains_key copy_from_slice " +
			"copy_within difference drain ends_with entry extend_from_slice extract_if fill fill_with first " +
			"first_chunk first_key_value first_mut front front_mut get get_key_value get_many_mut get_mut " +
			"get_unchecked get_unchecked_mut intersection into_boxed_slice into_keys into_values into_vec is_disjoint " +
			"is_empty is_subset is_superset join key keys last_chunk last_key_value last_mut leak lower_bound " +
			"make_contiguous or_default or_insert or_insert_with or_insert_with_key partition_point pop pop_back " +
			"pop_first pop_front pop_if pop_last push push_back push_front range range_mut rchunks remove " +
			"remove_entry repeat reserve reserve_exact resize resize_with retain retain_mut reverse rotate_left " +
			"rotate_right rsplit select_nth_unstable set_len shrink_to shrink_to_fit sort sort_by sort_by_cached_key " +
			"sort_by_key sort_unstable sort_unstable_by sort_unstable_by_key splice split_at split_at_checked " +
			"split_at_mut split_first split_first_mut split_last split_off starts_with strip_prefix strip_suffix swap " +
			"swap_remove swap_with_slice symmetric_difference to_vec truncate try_insert try_reserve union " +
			"upper_bound values values_mut windows ",
		// str, String, char, OsStr, Path
		"ancestors as_bytes as_encoded_bytes as_mut_str as_os_str as_path as_str bytes canonicalize char_indices " +
			"chars components display encode_utf16 encode_utf8 eq_ignore_ascii_case escape_debug escape_default " +
			"escape_unicode exists extension file_name file_prefix file_stem has_root insert_str into_boxed_path " +
			"into_boxed_str into_bytes into_os_string into_string is_absolute is_alphabetic is_alphanumeric is_ascii " +
			"is_ascii_alphabetic is_ascii_alphanumeric is_ascii_control is_ascii_digit is_ascii_graphic " +
			"is_ascii_hexdigit is_ascii_lowercase is_ascii_punctuation is_ascii_uppercase is_ascii_whitespace " +
			"is_char_boundary is_control is_digit is_dir is_file is_lowercase is_numeric is_relative is_symlink " +
			"is_uppercase is_whitespace len_utf16 len_utf8 lines make_ascii_lowercase make_ascii_uppercase " +
			"match_indices matches metadata parent parse push_str read_dir read_link replace_range replacen rmatches " +
			"rsplit_once rsplitn set_extension set_file_name split split_ascii_whitespace split_inclusive split_once " +
			"split_terminator split_whitespace splitn symlink_metadata to_ascii_lowercase to_ascii_uppercase to_digit " +
			"to_lowercase to_os_string to_path_buf to_str to_string to_string_lossy to_uppercase trim trim_ascii " +
			"trim_end trim_end_matches trim_matches trim_start trim_start_matches try_exists with_extension " +
			"with_file_name ",
		// traits of the prelude and of std::ops, fmt, hash, error
		"add add_assign alternate as_any as_error_ref backtrace bitand bitor bitxor borrow borrow_mut " +
			"build_hasher cause clone clone_from cloned_into debug_list debug_map debug_set debug_struct debug_tuple " +
			"default deref deref_mut description div div_assign downcast downcast_mut downcast_ref drop entries field " +
			"finish finish_non_exhaustive fmt from from_str hash hash_one index index_mut into is mul mul_assign neg " +
			"not pad pad_integral precision provide rem shl shr sign_plus source sub sub_assign to_owned " +
			"to_socket_addrs try_from try_into try_unwrap type_id width write_char write_fmt write_str write_u8 ",
		// numbers
		"abs abs_diff acos asin atan atan2 cbrt ceil checked_add checked_add_signed checked_div checked_mul " +
			"checked_neg checked_next_multiple_of checked_pow checked_rem checked_shl checked_shr checked_sub clamp " +
			"copysign cos cosh count_ones count_zeros div_ceil div_euclid exp exp2 floor fract from_be_bytes hypot " +
			"ilog ilog10 ilog2 is_finite is_infinite is_multiple_of is_nan is_negative is_normal is_positive " +
			"is_power_of_two is_sign_negative is_sign_positive isqrt leading_ones leading_zeros ln ln_1p log log10 " +
			"log2 mul_add next_multiple_of next_power_of_two overflowing_add overflowing_mul overflowing_sub pow powf " +
			"powi recip rem_euclid reverse_bits round round_ties_even saturating_add saturating_add_signed " +
			"saturating_mul saturating_pow saturating_sub signum sin sin_cos sinh sqrt swap_bytes tan tanh to_be " +
			"to_be_bytes to_bits to_degrees to_le to_le_bytes to_ne_bytes to_radians total_cmp trailing_ones " +
			"trailing_zeros trunc unsigned_abs wrapping_add wrapping_mul wrapping_neg wrapping_shl wrapping_shr " +
			"wrapping_sub ",
		// cells, pointers, sync, threads, channels, time, futures
		"as_micros as_millis as_nanos as_secs as_secs_f32 as_secs_f64 await call call_once cast cast_mut " +
			"checked_duration_since compare_exchange compare_exchange_weak downgrade duration_since elapsed fetch_add " +
			"fetch_and fetch_max fetch_min fetch_or fetch_sub fetch_update force get_or_init get_or_try_init " +
			"into_inner into_raw is_finished is_null is_poisoned is_terminated load lock make_mut notify_all " +
			"notify_one offset park poll poll_next poll_ready ptr_eq read recv recv_timeout send set spawn store " +
			"strong_count subsec_micros subsec_millis subsec_nanos sync_all sync_data thread try_borrow " +
			"try_borrow_mut try_iter try_lock try_read try_recv try_send try_write unpark update upgrade wait " +
			"wait_for wait_timeout wait_timeout_while wait_while wake wake_by_ref waker weak_count with with_borrow " +
			"with_borrow_mut write ",
		// io, fs, net, process, env
		"accept arg args bind buffer bytes_read code connect consume create create_new current_dir env env_clear " +
			"env_remove envs exit_ok file_type fill_buf flush get_ref id incoming into_parts is_terminal kill kind " +
			"len_hint local_addr mode modified open output path peer_addr permissions pid raw_os_error read_exact " +
			"read_line read_to_end read_to_string read_until read_vectored readonly recv_from rewind seek send_to " +
			"set_nonblocking set_permissions set_read_timeout set_readonly set_write_timeout shutdown signal status " +
			"stderr stdin stdout stream_position success try_clone try_wait wait_with_output write_all write_vectored ",
	} {
		for name := range strings.FieldsSeq(group) {
			names[name] = true
		}
	}
	return names
}()
