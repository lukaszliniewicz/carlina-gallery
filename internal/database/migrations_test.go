package database

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"
)

func TestMigrationErrorsKeepTheirCausePrivate(t *testing.T) {
	sentinel := errors.New("private migration detail")
	err := &migrationApplyError{version: 58, err: sentinel}
	if !errors.Is(err, sentinel) || strings.Contains(err.Error(), "private") {
		t.Fatalf("message %q, keeps its cause: %t", err, errors.Is(err, sentinel))
	}
}

func TestLoadMigrations(t *testing.T) {
	t.Parallel()

	migrations, err := LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations() error = %v", err)
	}
	if len(migrations) != 206 {
		t.Fatalf("len(migrations) = %d, want 206", len(migrations))
	}
	want := []struct {
		version  int64
		name     string
		checksum string
		contains string
	}{
		{1, "installation", "7c34cba1b71a050b2d6b8db66b3d4b0e852eb44a9f4703d861fa92a6e944920f", "carlina.installation"},
		{2, "jobs_and_outbox", "9c764ecfa37bbb23ce184fe5e339c3396fed5e6dd08acb9501809269de8e02ca", "carlina.outbox"},
		{3, "managed_catalog", "71e6dbb64d442624a3d4b1af7a4d24e6da496912873bd84d0ccf1534a4f7981b", "carlina.asset_revisions"},
		{4, "media_inspection_locations", "1ac8c6d414c14b8adf904d18d0fa898fd50d21938fbb243528c4c298500b7220", "carlina.asset_locations"},
		{5, "identity_and_access", "6ede07281d934c0f6d11171d43e5e77ea9470e88734f43914c1449810f65c549", "carlina.sessions"},
		{6, "nextcloud_credential_cleanup", "d324a07edb930c7a585ab69750c877d9f0b80b38109282840ff047302398e06e", "carlina.nextcloud_credential_cleanups"},
		{7, "nextcloud_source_inventory", "e45315d81d7a4263b16bf56c972c81a0db381543bc7a08d49796b19077ea5062", "carlina.source_objects"},
		{8, "source_materialization", "7fbae02a0f44cfe24e4cc486a132e1e30781cc873f298cbe10cb77ddc1181a2d", "carlina.source_materializations"},
		{9, "scheduled_source_reconciliation", "37056dce9687622eb493bc9715399cfe58b5ab77471248da17db52eedce5b87d", "source_grants_reconcile_due"},
		{10, "derivative_catalog", "1d3e7f5fa0fc7dd00000406d87ac3545dc3e4373ad022dcdc80e4570d66c35e3", "carlina.derivatives"},
		{11, "semantic_embeddings", "7ea7fdeaa779586ab54787fb730181b3041ed077992a3c3b98a38eabd5cc2239", "carlina.asset_embeddings"},
		{12, "source_selection", "7bf71ec206d71223be9f2b74278c7110fa504d7b9d1c2f783594e5bebfc7b6c7", "carlina.source_bindings"},
		{13, "generic_source_bindings_local_readonly", "f70e19a201df28fdd4d348888424445fb833c65f8013f6826bc18da2c9ffc057", "SET CONSTRAINTS ALL IMMEDIATE"},
		{14, "runtime_configuration", "cc4d9622eedccec729ec3db190eda7d8e7273c996199fc2a39aceb84d29b454e", "carlina.runtime_configuration_revisions"},
		{15, "credential_key_rewrap", "eaedb30331e91ac3fd6813bbe7b7657879bd4103fe39e212d60ea6d1b101f290", "carlina.credential_key_attestations"},
		{16, "nextcloud_runtime_authority", "ed048ca1ee5c089beb882a6b05b41e76c860377b2c8195bfb09227958afb81c0", "carlina.nextcloud_runtime_revisions"},
		{17, "derivative_onboarding_presets", "b768e4017d91d8bcd1bceba22cc78065a13bc57594885b90bcafec8849101c2a", "maximum_quality"},
		{18, "derivative_policy_digest_repair", "c5d6beb6da5aa9a5a2210e50835e0e69fe20443294e09c4029526a57b91fdd12", "b088f6b7a318957bec373eadd5f67d31709c4c250bd3ee72f892b28a0b6270ea"},
		{19, "initial_library_onboarding_ai_skip", "21cffacc3414a71faafb9cd61f6d4775a35500f168ff434395cb9aef1b31dcac", "carlina.initial_library_onboarding_ai_skips"},
		{20, "upload_intake", "3ee406b4f2cf40a800e1748edc59e5286c7736f5d8a46e5aa8862d4b2ed94d70", "carlina.upload_intents"},
		{21, "nextcloud_upload_resume", "d9ee32b3489b46eec7c5caa1f3eb08fa0fc662bdb8ef0455d00a3b4db2f8d710", "carlina.sync_upload_intent_from_source_materialization"},
		{22, "source_preparations", "9e7327acc32fdaf8258efccef781af151df695b104297f6fd29bf005e0511381", "carlina.source_preparations"},
		{23, "derivative_policy_v2_definitions", "edb7244f9f5a1e5c8b9b03b11f9ef409975e95e78e930de3d1ff080a871f7fd7", "carlina.derivative_policy_v2_definitions"},
		{24, "derivative_operations", "442a0c7b19dd58e8f327e3e89d5987125b03833c66d15ad521b8b435bae942a7", "carlina.derivative_operations"},
		{25, "deep_zoom_pyramids", "b7b870d1ced8d3f0140737419383212997974e89c37863eb8abc5d63ff80a239", "carlina.deep_zoom_pyramids"},
		{26, "deep_zoom_cache_reclamation", "7553d3d8714be70f272479206f0cf7881c51d02ba2e6281702acfe581a58c97f", "carlina.deep_zoom_evictions"},
		{27, "asset_revision_date_facts", "ca37353e0dccaf36362dd7993ab9d73fe6c70476240431c219fda65935ca6cb6", "carlina.asset_revision_date_facts"},
		{28, "capture_timezone_policy", "1f1f750165f225891dca3d2186a16baf29f80fe2a7d74c95549d84bac6d851a0", "carlina.capture_timezone_policy_revisions"},
		{29, "capture_date_candidates", "dad59f75cedd3d2bce3ecf5c64a44f7c2c6c09189b5b90a55da0f9ef62d2e644", "source_modified_at"},
		{30, "capture_timezone_effective_dates", "1e832af12a475c8037c9282a1aba348829252923e4b94802c5f386fb6efe2a18", "interpretation_scope"},
		{31, "capture_date_corrections", "ca391ac44fd55e3f1fe26a350bb72e4c2704433cada14754d40fc27c90033a6b", "capture_date_correction_revisions"},
		{32, "capture_date_candidate_backfill", "f8f90089af38fba255d0e1b131b9c5c7f8a94b0c0da962b21d1849b8254bcbea", "capture_date_candidate_backfill_runs"},
		{33, "catalog_filename_filters", "ce7d8a6c2243e822843dabd091cb1cb79340ceb8c4cdf5021c3a81690aed9d5c", "asset_revisions_ready_filename_trgm"},
		{34, "library_taxonomy_user_tags", "0e4919f91ce907ac29a44cda3f462bcbedbfb8ef02139279a18f79c99e2196b2", "carlina.user_tag_revisions"},
		{35, "catalog_tag_projection_epoch", "4377528b171bcd85215bf0867cd8a61ddf6f98bc5fd62ce70f35441814b5781e", "carlina.catalog_tag_projection_library_states"},
		{36, "static_collaborative_albums", "905d503d28e5c41ccecc8fbc473d6c99f90c0cbd157169272bb2d25da67ae902", "carlina.album_revisions"},
		{37, "user_asset_preferences", "14ceb8af2f39944757dd112e8f80b68190a29d457618e2aad3d4ef802728689e", "carlina.asset_preference_revisions"},
		{38, "static_album_covers", "29efd7769c99c673c4ac0eff7075bc33469adb56af44af8d73607cf42fec699b", "cover_asset_id"},
		{39, "static_album_member_captions", "bc436466dc4803af6afbd32ef7ec5454d7f9935abc33af48265dbaa35bd70fdf", "album_member_caption_revisions"},
		{40, "static_album_member_order", "74444bc2b0a21e41c23e86877c714dac5cb2fb72ac5b01bb83ea3306e262350f", "album_member_order_revisions"},
		{41, "smart_collaborative_albums", "7e9e23859b057bbc5b29428a51c20ee113dd4eb206da127129ca430fcd7d73a4", "smart_album_revisions"},
		{42, "library_asset_preferences", "42bc8602b93e3485b6d3a064ae4d2a7082cb008854fad4713ac7971d052a7f2a", "library_asset_preference_revisions"},
		{43, "source_mutation_managed_trash", "b31b038dcd258d21ac08774294c7187e5fe59032498a2477d29529f15cdffa79", "source_mutation_intents"},
		{44, "source_attachment_generation", "41e2c68c0582f88e1d151ebcff878301da7a09d63e4b2b5942c1153bf26e9de3", "source_attachment_generation"},
		{45, "nextcloud_dav_source_mutation", "1af21499cacce1c392c5775b9e6f645790de7ac0010840c80fe5be35efffe61b", "nextcloud_mutation_credential_holds"},
		{46, "trash_library_projection", "af270d678a2be972c740d5a542b4b5aac7b176ab74b7ae3e410da7028c444b19", "trash_library_projection_states"},
		{47, "source_mutation_batches", "385560cc881d2f11b0e028097e410bc8b35349074be81a49e6f5a2af4dd73065", "source_mutation_batches"},
		{48, "places_result_scopes", "bf43303bc2d7ce4157f03e789e40a3f0a0548a5f2e3580560ba359a948508507", "places_result_scopes"},
		{49, "search_result_scopes", "237db4a16310791f0decb09603869a823f5d875cf2c70ee61f6c480a6273665f", "search_result_scopes"},
		{50, "retention_policy_holds", "a7f5e3cfe8a632c59836721ccbde033ee786e6ecaa2dd738ec06d3934b779eca", "retention_library_policy_states"},
		{51, "managed_original_purge", "8c8cc0f728f13c0498960a912a688b993b42b86400a3687e0ca7b1ac9ac9455c", "managed_purge_intents"},
		{52, "library_derivative_policy_bindings", "f27c86d98ea6cb37388987c2311e0731d4cc31b21e1912c8f24e9b77cc578ed1", "library_derivative_policy_bindings"},
		{53, "installation_media_runtime", "04dea85956f0b90ee72ad5e7e17bd1d501f358e1b27c2beb260b4487621bd4ab", "media_runtime_profiles"},
		{54, "library_derivative_policy_activation", "02335471e74c1d3f19cf5ee4a8ce98101c79001ca799f9a48b2935edfe8d6c53", "library_derivative_policy_executable_current"},
		{55, "embedding_derivative_policy_scope", "2a3570aff544e0ce7d963cfbb6a4c6e7edb549b183e83a9a98bd69334dddcd90", "embedding_runs_policy_binding_scope_guard"},
		{56, "historical_derivative_preparation", "f117ef9465c20e810e1199178785c38e833c1e366012b29c2985537e69939a3d", "library_derivative_preparation_runs"},
		{57, "historical_derivative_preparation_execution", "ddcf9a4d9846a9b8c643fda88788484efb9f64c6f5f94b35789de77dedab2791", "library_derivative_preparation_work_activity"},
		{58, "derivative_policy_v3_settings", "4ff2a7d14b81e3cf4544ae4792eb64249620302855082fe718c09bbbc1311226", "carlina.derivative_policy_v3_definitions"},
		{59, "background_and_review_pregeneration", "57ded84f6ffadb769dddae20cda4242244c41e51a4915a3e858a3bad66ea28b6", "carlina.review_pregeneration_origins"},
		{60, "user_photo_surface_preferences", "d2cb7b4cd1a114bc16d39ad76c85666e15f29364c58e01c204877fed0e42ab96", "carlina.user_photo_surface_preferences"},
		{61, "source_preparation_stage_projection", "75a069dcdef25b8d00cf4abe7eb0efb020dd630ebf5901461de866b340fd6161", "carlina.source_preparation_stage_projections"},
		{62, "places_result_catalog_filter", "c821e1fb692bf4a1ff373451936b88bf7c6c57340c6878252edf60dcc161266f", "selector_document"},
		{63, "location_authority", "d2e6471ba9a76e880e3753b78054396bb00521e4040a2a14dbfec343a825bb9b", "asset_location_authority_revisions"},
		{64, "media_runtime_native_threads", "ccfa5acfd7d0af1ce4a4de772e23c2646d2cac4ad565ab6d388a709d77a088e9", "maximum_native_threads_per_job"},
		{65, "local_source_selected_descendant", "dd97266dd443a46e5d452fa2ed5b0e5028a1cc445a921892f126f5af0219bcbb", "local_root_path"},
		{66, "nextcloud_origin_runtime_settings", "2bb7759a875397f401d5e096e55062d15a86e31f3422abec788c69f05181efd4", "nextcloud_origin_definitions"},
		{67, "nextcloud_origin_exact_pins", "6fd056ef2a7f5d30f1bb85ec47db5a0da22588fca9fa6d373bab4dc5e7e1d7bd", "nextcloud_origin_pin_witnesses"},
		{68, "nextcloud_origin_administrator_commands", "a838ef50e3a80470f213a61d66cfd3a7fed376bd20043c7463ff23dfa58bb208", "nextcloud_origin_commands"},
		{69, "nextcloud_origin_validation_activation", "84ef01c6c7b637caaea383a3120f5771c93a41551fde851548f2fd14a935b1b2", "nextcloud_origin_validation_facts"},
		{70, "nextcloud_origin_validation_attempts", "fa6e87f44521bf6ddb2f3bdb4b5504317b0719cdc9e46af9decbe034d8e492ad", "nextcloud_origin_validation_attempts"},
		{71, "nextcloud_origin_runtime_cutover", "e04af8d9dbd1003598a9aab232985f747587ef5a4d2d36f59fd85f03e2d331a5", "origin_revision_id"},
		{72, "map_runtime_authority", "8563f73b93b1badd50e7bece76d8a1df833f54e06324744252bc6c564f844be6", "map_runtime_head"},
		{73, "source_object_stage_statement", "493806d641e7e5a7cb4828552cc0f294188806ad7932d27da2ae807280cdead4", "stage_objects_new"},
		{74, "source_object_derivative_statement", "634d628d151d55a6874fe4ddbb3d80634824d0fb7f9a43c82245638e4aa0638f", "derivative_objects_new"},
		{75, "inspection_lease_recovery", "72471363215f83c211c4079b6edbdad7792f648b648b18a52c47bb993a4fb5b6", "media.inspect"},
		{76, "source_input_reservations", "bdc21dfb861205da3da5b2b699b8411c02ae8be6998dcfc34631a4f13db88d3a", "carlina.source_input_reservations"},
		{77, "source_content_witnesses", "abc0395071e271679914b124a06763191064aded696fa9f257713a7a11751c91", "carlina.source_revision_inputs"},
		{78, "selection_decision_statement", "8528550d734fd696c73c215ec4279875917fa85880474ab8891dd470997e64fa", "selection_decisions_new"},
		{79, "dav_source_inaccessibility", "80bd27894dff538692759c5dc00ddb435b52372f37c594ddf5549e0c93e49bbc", "source_grants_state_value"},
		{80, "validation_cleanup_claims", "cea6b96f9c6619331572be20e8188026ed7482ea02903fb1aad48f6f729f48ce", "cleanup_claim_expires_at"},
		{81, "background_wake_generations", "1fa404b7225c4a728fcbf0d7f50358a2e969592f27e5b49dba92d39d7dd17eec", "carlina.library_background_pregeneration_wakes"},
		{82, "import_timeline_order", "c22ca6b4e52a2ed5adfed7b0735a6d8bfb33837083c19cb126fcf577395a774f", "assets_import_timeline"},
		{83, "policy_background_preparation", "dd98797520b515ae162268562d9b988a367a8a8ebd0f58b1020fe7843bfd5f36", "mode='policy'"},
		{84, "passive_visual_analysis", "b2483ccba76267ab3eb6807223b80affb87ea72e4a7cf9c6e2191eedbef79f53", "analysis_component_results"},
		{85, "direct_visual_analysis", "ccccd299042b69f28b7b9d0ceccdc08543bd0a8ceb8f9e8d2bd01a46fcd94cd2", "analysis_direct_bindings"},
		{86, "direct_single_attempt_execution", "b38fe94f222f52b2e835f45841d74ae7a39093fa1377fb5aa32c209390d04523", "analysis_item_retry_budget"},
		{87, "openai_multimodal_embeddings", "6f1eb07042ef28eb04a411decfad367a427e2781ef7572fe5bded70d2c4bee2b", "'openai_multimodal'"},
		{88, "source_processing_selection", "e1e511021109ac26ea9ed72fdac240f35911e7235e235ad7f9e65def916f4865", "carlina.source_processing_policies"},
		{89, "resumable_source_selection", "650ecce6d3a6608f6b98b4ba0f557204e4c0da43075b9bbd6e3e9d38272d9f32", "carlina.source_selection_activation_work"},
		{90, "embedding_processing_scopes", "d57d95cecf17ccccc81ee44110b96a859d7258a25bb988b3a960d4d6e48f94df", "carlina.embedding_run_source_scopes"},
		{91, "gallery_analysis_projection", "bcd3002346433255ad35789d71bc00c568a2234f7af35b696cf0e551861dfa31", "carlina.asset_analysis_projections"},
		{92, "gallery_analysis_tag_filters", "1524a1cbcd4ec8014f28882b5bd8a41344f870d53515d1f2527533edc3ebde42", "p_node_ids uuid[]"},
		{93, "embedding_input_reuse", "d27675ae2d7444d6d3e9b3d45a2d59f055af9599969061ee8ff9b87bf15d7f25", "reused_from_run_id"},
		{94, "embedding_cpu_maintenance", "59f9daaf5e401c5146456bf1ddbc379ab8377b990c3c0f1192d1c9a65971437e", "maintenance_generation"},
		{95, "shared_embedding_facts", "372daa47bf6989db7a6167f1baa51a5f611fa4571a0804c73baef4b70c11b395", "carlina.embedding_facts"},
		{96, "automatic_policy_refinement", "51d1753b52859015d843d250e6937e0f1bf93227c6d1c3e6e722fa37f8550a85", "policy_refinement"},
		{97, "finite_derivative_preparation", "28f40a3e0d0ca2bfc683ee599ca5d21912014abd7099eb347da7eef0ef19bb3c", "library_derivative_preparation_refinement_plans"},
		{98, "ordinary_derivative_reclamation", "a69828fea773fede0282c5867daa1e48ff05a6d6b6f764c86e1d33ed8f3c4346", "derivative_blob_reclamations"},
		{99, "single_preview_preparation", "4dd2507957c799f4d4274ca73ae632cf24816dd1d632a26d343f93778c71ac4c", "initial_pass_completed_at"},
		{100, "media_runtime_artifact_proof", "0c48f072c52bd9637af7cf81c34f34f6240ff84cdd15450f997513d70872d1f0", "media_runtime_capability_digest_v3"},
		{101, "remove_media_runtime_approval", "ae4791973099c03c0e667a459107a86d588707af1aeafa9008d650469f031761", "DROP TABLE carlina.media_runtime_profiles"},
		{102, "remove_setup_proof", "3728862965c223e01dd7d24923a3ab57492c509d372443ee67d848b78fea0275", "DROP TABLE carlina.bootstrap_proofs"},
		{103, "remove_event_table", "e24544ef11cc30648b7be555e437aefe84ae661bb9402090a4f1ef8a92bbdf78", "DROP TABLE carlina.outbox"},
		{104, "settings", "be30d425a75fcb716a71f24013179ccc8b6d07e20c9b6efbd06f1209d7e84d5c", "CREATE TABLE carlina.settings"},
		{105, "one_encryption_key", "b671e040ea1eb7bf9d6cd7883db0b092b1248a87307569685906620b8028ae80", "encryption_key_check bytea"},
		{106, "remove_preview_runs", "8d81f1b8a13d3e6bae77044ecce09f039b2e903fcff1d87cc18a59d97b2be009", "DROP TABLE carlina.library_derivative_preparation_commands"},
		{107, "previews", "40ee8a2b7586f6335ea99d0e450058975a8db84b93ec28e72fd0146a317af265", "CREATE TABLE carlina.previews"},
		{108, "saved_nextcloud_server", "d323d0b6f5f431c16e0ee837bfc0242a8b276d01ae8d418c148b3d97dcbd23db", "DROP COLUMN origin_revision_id"},
		{109, "work_follows_its_provider", "410817e17f9bc32acba8542b07422ce99c362898024ad1acaf029be87873c8e0", "DROP COLUMN origin_runtime_generation"},
		{110, "ai_providers", "c40b6af08c254030f4760edfcd0d07841f7743a1ad8bb0a201a03363ae04148e", "CREATE TABLE carlina.ai_provider_credentials"},
		{111, "import_limits", "57f78f750f0ee6956e2ff5b00aaddfbc7447ab03bf1e686a8fbb231466ac3a13", "DROP COLUMN byte_limit"},
		{112, "nextcloud_mutation_outcomes", "1f13c5992e036a3916bb230d2dc39ec8b2e36480e57ecbab3ef5f074528b21ed", "source.outcome_unknown"},
		{113, "new_files_in_old_places", "2540a367e8e10f06debf5b7541ccb464a9e1ff1224f0902487bf4c765edfd722", "mutation_state = 'active'"},
		{114, "photos_found_again", "b481256a64359930ea35e27271a6809f2745396a5c62abd163f09987a828e61f", "carlina.validate_found_nextcloud_photo"},
		{115, "retention_after_a_failed_restore", "87d90606b7a4700c397b52759cb21f831bad6f8ce6651dc606c7d0abb537cc3c", "carlina.validate_retention_projection_event"},
		{116, "remove_old_preview_schedulers", "b23c4887301c4baf18869391eb1d2589f145d19a97a2be036188f23fcc95fda8", "DROP TABLE carlina.library_background_pregeneration_wakes"},
		{117, "remove_preview_reclamation", "6d6886175176f0186e59a2615e474c55fb9c322742ca1dbd3dad65e3b2bc3037", "DROP TABLE carlina.derivative_blob_reclamations"},
		{118, "search_reads_previews", "fc0f0e13fe4ce1d6f466a5aa5fca9546e662c446fb40dc98ce8a9b133b60cdbc", "embedding_facts_one_per_revision"},
		{119, "analysis_reads_previews", "2c4a8ed9e0d18658222b617487890aacf6e385434f7552ecd9c5d3811417fe3e", "guard_analysis_item_job"},
		{120, "remove_old_previews", "75553ff238c71256b0edd74740d324b38fe01c600d0309dbc1b8f67ecdbbdb23", "DROP TABLE carlina.derivatives"},
		{121, "remove_preview_policies", "553c809e15b047578522fefe9712c27bae2d41056d93ef97d7ce5a989657683a", "DROP COLUMN derivative_policy_id"},
		{122, "remove_focal_point", "e076ff191f54e356abb7193f436021084e54476323d3fb980a519d769e9cc7b7", "DROP COLUMN focal_x"},
		{123, "name_preview_store", "5559e2c3fa2dcf109f72e61e067e10cb669a4b56bd803bde99d46d42c66c4b5b", "preview_store_id"},
		{124, "photo_versions", "11119aa91a02696dd01ac3704715e6a6271ae615788e2789ced391946c10e4c0", "carlina.asset_source_permitted"},
		{125, "names_as_they_are", "acf7d8faf6c8b426cfe077a986ec24b66a46c90becaf0d81a97058c0782d6b49", "source_objects_name_format"},
		{126, "local_folders_by_path", "77af64a1b959afe7ac63ba7227291c8333122552ce765a8c14f6c8ed79b0fbdf", "local_folder_identity"},
		{127, "work_stays_with_the_photo", "6766201046cecc1636c448a0d0ce98d15b448c1266ef107bd4203e0abc7e3658", "ALTER TABLE carlina.user_tag_states"},
		{128, "photo_details", "dbb080acd255f56877aebe55ff4b5d0d4c1f51281a1e3b7c2a73da58f3c20fbe", "camera_model"},
		{129, "photo_tags", "ad22e2b55a2802403884053204012fb2c1e7ddad3008174bdf9b2ff4421dde65", "photo_tags_now"},
		{130, "file_keywords", "f4d88052eeda30e87d5cabc92d1a2b4b71e3e9ad0590a81d30ed44764d5d432d", "revision_keywords"},
		{131, "preview_fingerprint", "d2948cac55b6c26cfb66c12fc575855aca6692dd7fd730778e662f0e18927a4d", "fingerprint"},
		{132, "import_marked_photos", "6201d2e269c84871b12968c8cfad8b647b4409d7ad84841d9eceaa438a81778d", "source_objects_to_import"},
		{133, "scan_folder_by_folder", "e42e5dd320c9df5629791a72fc1f39dc6a52677f0ee7b37f0dac6b9fe09acfa9", "source_folders"},
		{134, "sources_without_runtime_state", "40eb070991bb3eda83e8a1680db636b2d2178a2df47f9f8fad64b2bb9be3bca1", "DROP COLUMN runtime_available"},
		{135, "source_numbers", "5afca4df17d41aac4a4441ade1c7cf67a700f031a116432c10444dd4d1e42d3a", "ADD COLUMN waiting"},
		{136, "search_without_runs", "3e9218b44fcee36f30ae7a2beedcb97f89f4aca0c07522dddf88063d090d5563", "carlina.photo_vectors"},
		{137, "listed_photos", "512f8dbb9ab652c753ae10da2d766e9c30c36acfa974942d40e5210bf91a096f", "carlina.listed_photos"},
		{138, "one_date_for_a_photo", "8e419ff6c42dec7e5335305f71bdb9c73695c5845ceb7932c5548273c25b9c44", "name_date"},
		{139, "what_lists_need", "48d18a95a2b1ebee3a9257a7fe9fa3ac79f564841df158bc19eb83efcb254e17", "proportion"},
		{140, "places", "4666a7f2eaca624c0f75a013afa9637beeda94cc6e38a489b01b931006590b40", "carlina.places"},
		{141, "places_of_photos", "d60f15d9a8ea146cf2b2800375154ea59dd38da1ce15f9694319385546596bd9", "asset_locations_place"},
		{142, "albums_in_two_tables", "17fb0c22d1d34bc6ccb160d8b9ef44d97895b15994b913a36e18272c2e4f6e51", "album_photos"},
		{143, "the_trash_is_a_list", "a885eb7b6a31454bb0206c892fc9cb56ecd4cb24589b41c1c35965facb821c4c", "listed_photos_trashed"},
		{144, "changes_of_many_photos", "c801aae3e947b7686a0ecc788783ede0f116434959f08f88f2513f2abe9ba6d3", "corrected day"},
		{145, "cameras_and_purged_photos", "b20a0bf5a52526cee9829fad59a27c8c3364e0553593b16cb6b4e2fab6fd2a5f", "photo_details_camera"},
		{146, "smart_albums", "6e10a9353cfc23570a751b711cedbc3d273e32e345f58cda3e1eb5d1fbcb09c7", "albums_smart_arrange_themselves"},
		{147, "marks_during_a_restore", "1a49fe21e6b446edf2d983a3a830ab03da6d2c0bd743b61b1c33e51b211b3d1f", "'restore_pending'"},
		{148, "albums_by_hand", "162ae7726333ccb63fb3669775cd0daf8315d835fce150e7251e898080429d79", "arranged"},
		{149, "remove_old_results", "269a261600fb3b13e88d076e506689b178c190289547c730d9dac5fc49f59bf7", "places_result_library_states"},
		{150, "remove_old_single_changes", "93635c786c499018ba316acc55668fb6823500d832d15f40e4d4d5a12d14428d", "carlina.photo_file_ratings"},
		{151, "remove_old_moves", "ec873fb6f0c5ea62f159001b67fceb8175b11775b7b97b219eb34d4428d0cbd6", "carlina.source_mutation_batches"},
		{152, "remove_old_welcome", "1d17d41385fecd6cb0dac75db90428d30032a6919817301f89106169f56b08ef", "initial_library_onboarding_ai_skips"},
		{153, "what_ai_services_have_seen", "a5a8816bc1b313a4b54b86a21b825eef8da11be40c91338c2600276a60539713", "carlina.photo_descriptions"},
		{154, "the_queue_of_descriptions", "5d8c110c5d4c1aeb982f0f4854f3599999a517b26ba4346d8dc51576b3421242", "carlina.queue_photos"},
		{155, "programs", "947eefc14aed8683a84e7985263322de41d049dc374f31438a2ebce25fd840f6", "CREATE TABLE carlina.programs"},
		{156, "indexes_for_job_pointers", "5adb7a415ea1ecc5c018e5a4a11be4e2d8ed9a7b4b3d027d9602a6e11fcb07b7", "source_materializations_inspection_job"},
		{157, "drop_unused_revision_index", "9880d79cb2d665c5ca37a121aa27033dfbf8f1c1bcc0975e049a634ef6be8324", "asset_revisions_candidate_backfill_frontier"},
		{158, "one_consent_for_a_provider", "405a1f91f7b759421b98c8d179551cdf5cd7493e5b3ce18636da7bebbc048077", "carlina.consents"},
		{159, "providers_that_describe_photos", "a68c7ed0a209602a24a36c91edefb060e2722ded486d91e53c0b2785ca9e0b88", "openai_compatible"},
		{160, "problems_of_the_queue", "d0e06fec4162f4369963615bfcea2e0371bc55bea67b40ce9db988578a2a9c3a", "rests_until"},
		{161, "no_trash_in_nextcloud", "add1e56b7a653974855caae71b0d9e03ac2cc97a3950549aa1d02acba6d313b9", "'source.no_trash'"},
		{162, "switched_off_accounts_keep_photos", "09fc3a5ac2378f60600412cc678f50ac329026333411f4f6476c4521009fa14e", "asset_source_permitted"},
		{163, "pauses_between_deletions", "4d8dc1477d5f040492484e1ee4a624ac638ee23aa1a08aaf65498b477e889d5b", "next_deletion_at"},
		{164, "nextcloud_accounts_for_the_next_person", "bce96c6c6a846b29f071f971d27a87e9a9a73286bd3a9f9f8d04ec56cc68cf22", "external_identities_one_user"},
		{165, "the_trash_of_nextcloud_itself", "51dce374e336949ab8319a544dd6977421302bbba77b948deea5b8ad6eff9606", "trash_emptied_at"},
		{166, "what_programs_change", "3ece0e267c293d3e0a076a9dc10de93aede8112f0f0c953ea3141d300710480b", "CREATE TABLE carlina.change_log"},
		{167, "places_that_files_mention", "cb3fca8ce7429e7f704f90b33b533561d514c35695d5ca2c263e14f5d0656d5c", "mentions_place"},
		{168, "no_marks_of_a_library", "b07f70c41c3c6c4d6c9caba00f9747ad53970b9bc143a189745552b1f199f94c", "DROP TABLE carlina.library_asset_preference_states"},
		{169, "what_people_correct", "af7fdf197793da181418aae75119c9a4efb6abe9b27be418d3069b410711938f", "CREATE TABLE carlina.photo_corrections"},
		{170, "faces", "efb0e4fa164f8b29eede2761a01710609d0af1c1089a815d1e5ad57cb15ebd1b", "CREATE TABLE carlina.face_searches"},
		{171, "find_positions_by_their_photo", "b2d29ef94a95bcd123575ddb2755067b8b67e899288fea455372f1e04f7e2601", "asset_locations_asset"},
		{172, "tags_that_are_part_of_another", "3c21102aba9bccdd373967f62b5cbd7d8c86b142b3cc5b658060132a018acb60", "own_name"},
		{173, "check_a_list_of_tags_once", "06a64f61d74de357c109930b4bb73a1287be2a61ff696599d652744b7cab4cf7", "DROP TRIGGER taxonomy_version_nodes_complete"},
		{174, "log_what_programs_upload", "e11e41975ab6294673d8e2514f948d8fc76939aee4af0ead025254b4fd37b826", "upload_intents_log"},
		{175, "one_way_to_describe_photos", "f645f7acbedf9a8de34cf875654588d4f9fac86b1046c5b744497c8f70aef1cc", "DROP TABLE carlina.analysis_access_grants"},
		{176, "face_vectors", "3a48fec834b37c89fe1ce02825807ea34c4058596d096cbbacff52e2df700e90", "CREATE TABLE carlina.face_vectors"},
		{177, "photos_of_a_tag", "ed4efc679b32e12e4a66eea523e377c5eacf8ed519d0398dfe6d95e205b3eeab", "INCLUDE (asset_id)"},
		{178, "first_tags", "916b86e53b10d9af67bd68f1278b2223326e4af53f9e4db04888ab85d34a8223", "polish"},
		{179, "people", "fc73d971c99920954895753652da1623303c9423677b446a4bb65b81cd05cc7f", "CREATE TABLE carlina.people"},
		{180, "photos_that_were_not_purged", "ce954353b55299c1820f20099af8a3d9464f15af700200549b279fed6e7ddee8", "earlier.state='rolled_back'"},
		{181, "folders_that_may_change", "11c3e83a44a21a1d9ced7b05a9f533419428c947fd226c07c469c331dffea472", "validate_local_file_transition"},
		{182, "files_deleted_for_good", "8283fb0f52b5d948361d52b424df86c56a63b1447aaa1d4149b08054321646d5", "carlina.check_purge_of_file"},
		{183, "uploads_into_folders", "06c04539c0ef41140145c6217216bd337f4f21e9c207787e99f60a4b04e7b50d", "upload_intents_left_parts"},
		{184, "formats_of_previews", "13a4534d936b156242612d139b17d852f5f44cc15ccb839f78203847d055c330", "libjpeg-85"},
		{185, "log_changes_of_people", "8e0aa7fea2ac915a1b78056a4fd33acde6183bf98c4e9797c482c8ffb8dda20e", "'person'"},
		{186, "zoom_without_memory", "7803a6d3e89c68fe3e869a0bfa5703f401dc83faef4d2e65d25cc1fb372c23a3", "memory_mib"},
		{187, "files_that_move", "4d6baffdd189193dbbbaa4f8c52991e7060cb7595f2b5ec7ebd1b9201235b3bf", "carlina.is_moving"},
		{188, "ids_of_joined_people", "c9f77856b7df5af891353a7a8ec1a2906fe23484c670e3e3486e2884fe48411b", "people_joined"},
		{189, "folders_beside_each_other", "a60d567f83a435fe50637db84301dedaa57a492838c414f86ac350ed44c28648", "local_root_path"},
		{190, "announce_urgent_jobs", "df26353288da2160ebf3508ef4759f1ce343e8e0adb9021cc1e77850b8ed0fd6", "pg_notify"},
		{191, "model_of_the_gallery", "1282ccbd4c3749b510f07894f08c62057a2393143b6eb5c6a49a0cbae328f20d", "seconds_per_photo"},
		{192, "the_search_service_is_gone", "02427426c033967bc71c3abcd6497761f1c5263cfea6767cbc11bb4b8dbaa365", "service_spaces"},
		{193, "files_that_move_in_nextcloud", "2d40225cf6840370e47e024efaa1935ac4ab096343f84165a6e795daa53d6d73", "carlina.same_files"},
		{194, "notice_changes_on_the_disk", "53bb131c3aba362610d022f5a5872da76f9b028f5af7954eb0232fd2a037d04a", "changes_after_seconds"},
		{195, "tell_others_of_changes", "67948f3f323dfe457424b99bc1267d86033796d017e40739f5f933af4b8c0d02", "change_listeners"},
		{196, "faces_marked_by_hand", "cabe35ccf73f88da4951a99ba20b7c317bfb229bf7284dcb0929e785e322cecc", "faces_by_hand_revision"},
		{197, "change_a_folder_over_from_nextcloud", "713640843f7521dcf415a91b02c93c6e79631882c45707fc96d3840b0c7964ed", "changed_over_at"},
		{198, "nextcloud_files_on_the_disk", "fd76da959685dc3c36a871ee4bdd79a1171960c59c342460bfa3d38946239678", "disk_root_reference"},
		{199, "choices_of_folders_that_take_one_back", "333d1beaebd4bbe89fae34b0a4858e2ae718c33a93087ba19ed9f707de2381fd", "takes_back"},
		{200, "who_adds_a_removed_folder_again", "56b39f4c9291cbf28ab3cf8f5f2c281f9fd54a9a143b24d33865484f910eb6a7", "added_again"},
		{201, "one_account_for_two_people", "249909eeec250124a6deb0b6fe5494dcdd412ec68843ba2b55fca08da3b532c0", "same_files"},
		{202, "every_folder_name_on_the_disk", "521cb9655d498604a9d0ef4118cdefd19c229c4ef7dc96c6361dee106e842569", "disk_root_reference IS NOT NULL"},
		{203, "folders_left_out_while_one_is_added", "c0364223f52c559d605ef276ea81851b758e15a693c25f59b446ee43d2ecd315", "ADD COLUMN adding"},
		{204, "groups_joined_by_the_gallery", "a26ebe24574e8f939743323517eef855b7ca0138d256730d99934fe64b92111c", "ADD COLUMN by_gallery"},
		{205, "reasons_for_a_question", "ed21d8adc5e7a89a6b8fbc80e60dc9b32535f8fd6a371c5d590139cb3765fa8a", "ADD COLUMN reason"},
		{206, "somebody_without_a_face", "9ae64f2a0d92d148a1e458fc8b3e8665d0fa23ca6463a35f9a768a5055f0194c", "faces_without_a_place"},
	}
	for index, expected := range want {
		migration := migrations[index]
		if migration.Version != expected.version || migration.Name != expected.name {
			t.Errorf("migration[%d] = %+v", index, migration)
		}
		if migration.Checksum != expected.checksum {
			t.Errorf("migration[%d] checksum = %q, want immutable released checksum %q", index, migration.Checksum, expected.checksum)
		}
		if !strings.Contains(migration.SQL, expected.contains) {
			t.Errorf("migration[%d] SQL does not contain %q", index, expected.contains)
		}
	}
}

func TestPlanMigrationsRejectsMigration30ForAnOlderBinary(t *testing.T) {
	t.Parallel()
	current, err := LoadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(current) != 206 || current[205].Version != 206 {
		t.Fatalf("current migration count = %d, want 206 ending at schema 206", len(current))
	}
	legacyBinary := append([]Migration(nil), current[:29]...)
	applied := make([]AppliedMigration, 0, len(current))
	for _, migration := range current {
		applied = append(applied, AppliedMigration{
			Version: migration.Version, Name: migration.Name, Checksum: migration.Checksum,
		})
	}
	if _, err := PlanMigrations(legacyBinary, applied); err == nil || !strings.Contains(err.Error(), "newer than this binary") {
		t.Fatalf("PlanMigrations(old binary, migration 28 database) error = %v, want future-schema rejection", err)
	}
}

func TestLoadMigrationsRejectsInvalidSets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		files   fstest.MapFS
		wantErr string
	}{
		{name: "empty", files: fstest.MapFS{}, wantErr: "no embedded migrations"},
		{
			name: "invalid name",
			files: fstest.MapFS{
				"migrations/not-valid.sql": {Data: []byte("SELECT 1")},
			},
			wantErr: "invalid migration filename",
		},
		{
			name: "gap",
			files: fstest.MapFS{
				"migrations/000002_second.sql": {Data: []byte("SELECT 1")},
			},
			wantErr: "want contiguous version 1",
		},
		{
			name: "empty SQL",
			files: fstest.MapFS{
				"migrations/000001_first.sql": {Data: []byte(" \n")},
			},
			wantErr: "is empty",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := loadMigrations(test.files)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, test.wantErr)
			}
		})
	}
}

func TestPlanMigrations(t *testing.T) {
	t.Parallel()

	available := []Migration{
		{Version: 1, Name: "first", Checksum: "aaa"},
		{Version: 2, Name: "second", Checksum: "bbb"},
	}
	plan, err := PlanMigrations(available, []AppliedMigration{{Version: 1, Name: "first", Checksum: "aaa"}})
	if err != nil {
		t.Fatalf("PlanMigrations() error = %v", err)
	}
	if plan.CurrentVersion != 1 || plan.LatestVersion != 2 || len(plan.Pending) != 1 || plan.Pending[0].Version != 2 {
		t.Fatalf("plan = %+v", plan)
	}
}

func TestPlanMigrationsRejectsDrift(t *testing.T) {
	t.Parallel()

	available := []Migration{{Version: 1, Name: "first", Checksum: "aaa"}}
	tests := []struct {
		name    string
		applied []AppliedMigration
		wantErr string
	}{
		{name: "ahead", applied: []AppliedMigration{{Version: 1}, {Version: 2}}, wantErr: "newer than this binary"},
		{name: "version", applied: []AppliedMigration{{Version: 2, Name: "first", Checksum: "aaa"}}, wantErr: "want 1"},
		{name: "name", applied: []AppliedMigration{{Version: 1, Name: "renamed", Checksum: "aaa"}}, wantErr: "binary expects"},
		{name: "checksum", applied: []AppliedMigration{{Version: 1, Name: "first", Checksum: "changed"}}, wantErr: "checksum differs"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := PlanMigrations(available, test.applied)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, test.wantErr)
			}
		})
	}
}
