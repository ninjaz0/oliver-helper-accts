// The page that a gift link opens. A greeting card will be unwrapped here. Without
// one it goes on at once, to where codes are redeemed.
import { giftFrom } from './gifts.js';

const gift = giftFrom(location.hash);
location.replace(gift ? '/#redeem=' + encodeURIComponent(gift.code) : '/');
